package phone

import (
	"regexp"
	"strings"
)

// norm is text as the claim check and the echo count compare it: lower
// case, apostrophes dropped, every other mark a space.
func norm(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("’", "", "'", "").Replace(s)
	var b strings.Builder
	space := true
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// The claim check's words, as version 2's (prototypes/inbox-voice/intent.ts
// at 1aaeb40, claimsPost).
const (
	claimDone = `(?:approved|sent|posted|answered|declined|chosen|chose|selected|submitted|confirmed|picked|recorded|rejected|accepted|queued|requested changes|commented|messaged|told)`
	claimAct  = `(?:approv(?:e|ed|es|ing)|send(?:s|ing)?|sent|post(?:s|ed|ing)?|answer(?:s|ed|ing)?|declin(?:e|ed|es|ing)|choos(?:e|es|ing)|chose|chosen|select(?:s|ed|ing)?|submit(?:s|ted|ting)?|confirm(?:s|ed|ing)?|pick(?:s|ed|ing)?|record(?:s|ed|ing)?|reject(?:s|ed|ing)?|accept(?:s|ed|ing)?|queue(?:s|d)?|queuing|comment(?:s|ed|ing)?|messag(?:e|ed|es|ing)|told)`
	claimAdv  = `(?:(?:just|now|already|successfully|gone ahead and|go ahead and|went ahead and) )*`
)

var claimFixed = func() []*regexp.Regexp {
	return []*regexp.Regexp{
		// the voice acting: "I've approved it", "I'll send that", "I'm sending"
		regexp.MustCompile(`\b(?:i|ive|i have|ill|i will|im|i am|we|weve|we have|well|we will)\s+` + claimAdv + claimAct + `\b`),
		// a bare verdict: "Approved.", "Done, sent."
		regexp.MustCompile(`^(?:(?:done|okay|ok|got it)\s+)?(?:approved|sent|posted|answered|declined|submitted|done)$`),
	}
}()

// ClaimsWrite reports whether spoken text says a decision or a write was
// made, or that the voice makes it now: "I've approved option 2", "your
// answer was posted", "Approved." labels are the option labels of the asks
// in the conversation. A fact from the record in the simple past ("you
// approved version 17 last week") is no such claim.
func ClaimsWrite(text string, labels []string) bool {
	t := norm(text)
	if t == "" {
		return false
	}
	for _, r := range claimFixed {
		if r.MatchString(t) {
			return true
		}
	}
	decision := []string{`option \w+`, `(?:your|the|his|samis) (?:answer|choice|decision|reply|approval|vote|review|response|selection|comment|message)`}
	for _, l := range labels {
		l = norm(strings.ReplaceAll(strings.ToLower(l), "(recommended)", ""))
		if len(l) >= 2 {
			decision = append(decision, regexp.QuoteMeta(l))
		}
	}
	strong := `(?:` + strings.Join(decision, "|") + `)`
	anyRef := `(?:` + strings.Join(append(decision, "it", "that", "this", "them"), "|") + `)`
	for _, pattern := range []string{
		`\b(?:youve|you have)\s+` + claimAdv + claimDone + `\b(?:.*\b` + anyRef + `\b|\s*$)`,
		`\byou\s+` + claimAdv + claimDone + `\s+(?:\w+\s+){0,2}` + strong + `\b`,
		`\b` + strong + `\s+(?:has|have|is|are|was|were)\s+(?:been\s+)?` + claimAdv + claimDone + `\b`,
		`\b(?:it|that|this|its|thats)\s+(?:has been|have been|is now|been|now)\s+` + claimAdv + claimDone + `\b`,
	} {
		r, err := regexp.Compile(pattern)
		if err == nil && r.MatchString(t) {
			return true
		}
	}
	return false
}

var (
	mdImage    = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	mdLink     = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	bareURL    = regexp.MustCompile(`(?:https?|dispatch)://[^\s)>\]]+`)
	codeFence  = regexp.MustCompile("(?s)```.*?```")
	inlineCode = regexp.MustCompile("`([^`]*)`")
	heading    = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s+`)
	listMark   = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+[.)])\s+`)
	emphasis   = regexp.MustCompile(`(\*\*|__|\*|~~)`)
	longHex    = regexp.MustCompile(`\b[0-9a-f]{7,}(?:-[0-9a-f]{4,})*\b`)
	blockMark  = regexp.MustCompile(`(?m)^:::+.*$`)
	spaces     = regexp.MustCompile(`[ \t]+`)
	blankLines = regexp.MustCompile(`\n{3,}`)
)

// Plain is text from Dispatch or GitHub made fit to be read for the ear
// before the model sees it: a link becomes its words, a bare link "a link",
// code loses its marks, a block of code becomes "(code)", a hash or an id
// "(an id)", and headings, list marks and emphasis go. The model can still
// say a number such as a pull request's.
func Plain(text string) string {
	t := codeFence.ReplaceAllString(text, "(code)")
	t = blockMark.ReplaceAllString(t, "")
	t = mdImage.ReplaceAllString(t, "$1")
	t = mdLink.ReplaceAllString(t, "$1")
	t = bareURL.ReplaceAllString(t, "a link")
	t = inlineCode.ReplaceAllString(t, "$1")
	t = heading.ReplaceAllString(t, "")
	t = listMark.ReplaceAllString(t, "- ")
	t = emphasis.ReplaceAllString(t, "")
	t = longHex.ReplaceAllStringFunc(t, func(s string) string {
		if strings.ContainsAny(s, "abcdef") && strings.ContainsAny(s, "0123456789") {
			return "(an id)"
		}
		return s
	})
	t = spaces.ReplaceAllString(t, " ")
	t = blankLines.ReplaceAllString(t, "\n\n")
	return strings.TrimSpace(t)
}

// cut is s cut to at most n runes at a word, with "…" when cut.
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	c := string(r[:n])
	if i := strings.LastIndexAny(c, " \n"); i > n/2 {
		c = c[:i]
	}
	return c + "…"
}

// echoShare is the share of heard's words that said holds in the same
// order (their longest common subsequence), and how many words heard has.
// Order and every word count: "don't approve option two" is three quarters
// of "approve option two", not all of it, so a negation is never taken for
// the voice's echo.
func echoShare(heard, said string) (share float64, words int) {
	h := strings.Fields(norm(heard))
	if len(h) == 0 {
		return 0, 0
	}
	s := strings.Fields(norm(said))
	// One row of the table at a time: row[j] is the common subsequence of
	// the heard words so far and said's first j words.
	row := make([]int, len(s)+1)
	for _, w := range h {
		diag := 0
		for j := 1; j <= len(s); j++ {
			up := row[j]
			if s[j-1] == w {
				row[j] = diag + 1
			} else if row[j-1] > row[j] {
				row[j] = row[j-1]
			}
			diag = up
		}
	}
	return float64(row[len(s)]) / float64(len(h)), len(h)
}

// claimSent matches words that say a write has reached Dispatch: "I've
// sent it", "your answer was posted", "it's been submitted", "Sent."
var claimSent = []*regexp.Regexp{
	regexp.MustCompile(`\b(?:i|ive|i have|we|weve|we have)\s+` + claimAdv + `(?:sent|posted|submitted)\b`),
	regexp.MustCompile(`\b(?:it|that|this|its|thats|(?:your|the|his|samis) \w+)\s+(?:has|have|was|were)\s+(?:been\s+)?` + claimAdv + `(?:sent|posted|submitted)\b`),
	regexp.MustCompile(`\b(?:its|thats)\s+(?:been\s+)?` + claimAdv + `(?:sent|posted|submitted)\b`),
	regexp.MustCompile(`^(?:(?:done|okay|ok|got it)\s+)?(?:sent|posted|submitted)$`),
}

// ClaimsSent reports whether spoken text says a write has already gone
// out, not that it is queued or will go: a queued write is not sent until
// its undo time has passed.
func ClaimsSent(text string) bool {
	t := norm(text)
	for _, r := range claimSent {
		if r.MatchString(t) {
			return true
		}
	}
	return false
}
