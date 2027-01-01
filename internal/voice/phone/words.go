package phone

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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

// sentWords are the words that say a write went out, or a decision was
// made: a queued approval is not approved, nor a queued answer answered,
// until it leaves. A review's verdict is made by approving or by
// requesting changes ("I requested changes", "I asked for changes", "I
// sent it back", "I rejected it").
const sentWords = `(?:sent|posted|submitted|approved|declined|answered|done|rejected|requested changes|asked for changes|signed off|commented|messaged|left (?:a |the |your |his )?(?:comment|note|message))`

// writeNouns are what a claim names as sent: "your answer was sent". A
// document is not among them: "the spec was approved last week" is a fact.
const writeNouns = `(?:answer|choice|decision|reply|approval|review|response|selection|comment|message|vote|request|verdict)`

// claimSent matches words that say a write has reached Dispatch: "I've
// sent it", "your answer was posted", "it's been submitted", "Approved.",
// "Changes requested.", "changes have been requested", "it went through".
var claimSent = []*regexp.Regexp{
	regexp.MustCompile(`\b(?:i|ive|i have|we|weve|we have)\s+` + claimAdv + sentWords + `\b`),
	regexp.MustCompile(`\b(?:it|that|this|(?:your|the|his|samis) ` + writeNouns + `)\s+(?:has|have|was|were)\s+(?:been\s+)?` + claimAdv + sentWords + `\b`),
	regexp.MustCompile(`\b(?:its|thats)\s+(?:been\s+|all\s+)?` + claimAdv + sentWords + `\b`),
	regexp.MustCompile(`\b(?:it|that|this|(?:your|the|his|samis) ` + writeNouns + `)\s+` + claimAdv + `(?:went|has gone|have gone|got) (?:through|out)\b`),
	regexp.MustCompile(`\b(?:its|thats)\s+` + claimAdv + `gone (?:through|out)\b`),
	regexp.MustCompile(`\bchanges\s+(?:have|has)\s+(?:now\s+)?been\s+` + claimAdv + `requested\b`),
	regexp.MustCompile(`^(?:(?:done|okay|ok|got it|all set)\s+)?(?:` + sentWords + `|changes requested)$`),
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

// claimKindWords are, for the functions whose writes a claim can speak
// of, the words that name them.
var claimKindWords = []struct {
	re    *regexp.Regexp
	kinds []string
}{
	{regexp.MustCompile(`\b(?:approv|changes|sign(?:ed)? off|reject|sent it back)`), []string{"review"}},
	{regexp.MustCompile(`\b(?:answer|option|choice|chose|picked|selected|selection)`), []string{"answer_ask"}},
	{regexp.MustCompile(`\b(?:declin|reject)`), []string{"decline_ask"}},
	{regexp.MustCompile(`\b(?:comment|posted)`), []string{"comment"}},
	{regexp.MustCompile(`\b(?:messag|told|asked)`), []string{"ask_agent", "tell_agent"}},
	{regexp.MustCompile(`\b(?:delet|remov)`), []string{kindDelete}},
	{regexp.MustCompile(`\b(?:withdr|took (?:it |that )?back|taken back)`), []string{kindWithdraw}},
}

// claimKinds are the functions whose writes a claim speaks of, by its
// words; none for a claim that names no kind ("it was sent").
func claimKinds(text string) []string {
	t := norm(text)
	var kinds []string
	for _, k := range claimKindWords {
		if k.re.MatchString(t) {
			kinds = append(kinds, k.kinds...)
		}
	}
	return kinds
}

// claimVerdictWords are the words that name a review's verdict in a claim.
var claimVerdictWords = []struct {
	re      *regexp.Regexp
	verdict string
}{
	{regexp.MustCompile(`\b(?:approv|sign(?:ed)? off)`), verdictApprove},
	{regexp.MustCompile(`\b(?:changes|reject|sent it back)`), verdictChanges},
}

// claimVerdicts are the review verdicts a claim speaks of, by its words:
// "I approved it" claims an approval, "changes requested" a request for
// changes; none for a claim that names no verdict.
func claimVerdicts(text string) []string {
	t := norm(text)
	var out []string
	for _, v := range claimVerdictWords {
		if v.re.MatchString(t) {
			out = append(out, v.verdict)
		}
	}
	return out
}

// undoLead and undoTail are the words a plain spoken undo may begin and
// end with besides its own.
var (
	undoLead = map[string]bool{"no": true, "stop": true, "wait": true, "please": true, "oh": true, "oops": true, "hey": true}
	undoTail = map[string]bool{"please": true, "now": true}
)

// plainUndos are the whole requests a plain spoken undo is, as norm
// gives them.
var plainUndos = map[string]bool{
	"undo": true, "undo that": true, "undo it": true, "undo this": true,
	"cancel": true, "cancel that": true, "cancel it": true, "cancel this": true,
	"dont send": true, "do not send": true,
	"dont send it": true, "dont send that": true, "dont send this": true,
	"do not send it": true, "do not send that": true, "do not send this": true,
	"dont do it": true, "dont do that": true, "do not do it": true, "do not do that": true,
}

// plainUndo reports whether text is a plain request to take back the
// newest write, and nothing else: "Undo.", "No, cancel that.", "Don't send
// it." A question, or words that name a write ("undo the comment"), is
// not one: the voice's undo call takes those.
func plainUndo(text string) bool {
	if strings.Contains(text, "?") {
		return false
	}
	toks := strings.Fields(norm(text))
	for len(toks) > 0 && undoLead[toks[0]] {
		toks = toks[1:]
	}
	for len(toks) > 0 && undoTail[toks[len(toks)-1]] {
		toks = toks[:len(toks)-1]
	}
	return plainUndos[strings.Join(toks, " ")]
}

// undoVerb is a request to take a write back, in norm's words. "dont send"
// is one: Sami asks that a write not go out.
var undoVerb = regexp.MustCompile(`\b(?:undo|cancel|take (?:it |that |this |them )?back|pull (?:it |that |this )?back|delete|remove|withdraw|retract|revert|unsend|scratch|(?:dont|do not) (?:send|post))\b`)

// undoNegations are the words that, before an undo verb in its clause, ask
// for no undo: "don't undo that", "I don't want you to cancel it", "never
// undo it". "no need" is one too ("No need to undo it.").
var undoNegations = map[string]bool{"dont": true, "not": true, "never": true, "wont": true, "shouldnt": true, "cant": true,
	"didnt": true, "doesnt": true}

// undoNegated reports whether the undo verb at m in t, one clause as norm
// gives it, asks for no undo: a word of undoNegations, or "no need", comes
// before it in its clause, after the undo verb before it. Only the clause
// counts: in "Don't send the billing one, undo the nightly one." the
// second verb is asked for, and the "dont" of a "dont send" negates no
// verb after it.
func undoNegated(t string, m []int) bool {
	from := 0
	for _, v := range undoVerb.FindAllStringIndex(t[:m[0]], -1) {
		from = v[1]
	}
	before := strings.Fields(t[from:m[0]])
	for i, w := range before {
		if undoNegations[w] || w == "need" && i > 0 && before[i-1] == "no" {
			return true
		}
	}
	return false
}

// undoRequest reads Sami's words for an undo: asked when they hold an undo
// verb that no negation comes before in its clause (undoNegated), negated
// when each undo verb they hold has one ("Don't undo that."). Words with
// no undo verb are neither (Sol's seventh review: the voice's undo call
// after such words took back his newest write).
func undoRequest(heard string) (asked, negated bool) {
	for _, clause := range undoClause.Split(heard, -1) {
		t := norm(clause)
		for _, m := range undoVerb.FindAllStringIndex(t, -1) {
			if undoNegated(t, m) {
				negated = true
			} else {
				asked = true
			}
		}
	}
	return asked, negated && !asked
}

// undoClause splits an undo request into its clauses: at punctuation, and
// at the words that join two ("Undo the last answer but don't undo the
// nightly one.").
var undoClause = regexp.MustCompile(`(?i)[,.;:!?]+|\s+(?:and|but|or|so|then|because|though|although|while)\s+`)

// undoSentence splits Sami's words since the voice last spoke into his
// sentences.
var undoSentence = regexp.MustCompile(`[.!?]+`)

// undoLast is the index of the last of sentences that holds an undo verb,
// asked for or not, or -1 when none does: his last undo request.
func undoLast(sentences []string) int {
	for i := len(sentences) - 1; i >= 0; i-- {
		if undoVerb.MatchString(norm(sentences[i])) {
			return i
		}
	}
	return -1
}

// undoScope is the part of heard that his last undo request holds: from
// the last sentence that holds an undo verb (undoLast) to the end. Words
// since the voice last spoke can hold more than one request ("Take back the
// billing one. Take back the nightly one."), and the last one is what he
// asks now, also when it asks for none ("Undo the nightly one. Actually,
// don't undo it."); heard holds no undo verb, it is all of heard.
func undoScope(heard string) string {
	parts := undoSentence.Split(heard, -1)
	if i := undoLast(parts); i >= 0 {
		return strings.Join(parts[i:], ". ")
	}
	return heard
}

// nameNegations are the words that set aside what their clause names after
// them: "not the nightly one", "everything but the nightly one", "keep the
// nightly one".
var nameNegations = map[string]bool{"not": true, "never": true, "but": true, "except": true, "without": true, "keep": true, "leave": true,
	"keeping": true, "leaving": true}

// undoNames are the stems of the words in heard that can name a write
// (contentWords, and not undoGeneric): named, those his last undo request
// (undoLast) takes, and aside, those that can never be taken back. Each
// clause (undoClause) is read on its own. A clause that holds an undo
// verb no negation comes before (undoNegated) asks for an undo: what it
// names is taken, but what follows a word of nameNegations, or an undo
// verb that is negated, is set aside ("Undo the billing comment, not the
// nightly one."). Every other clause sets aside all it names: one whose
// undo verbs are negated ("but don't undo the nightly answer"), one that
// keeps a write ("and keep the nightly one"), and one with no undo verb,
// such as a sentence after the request ("Undo it. The nightly answer was
// fine."). A clause that asks for an undo in an earlier request names
// nothing: the last request is what he asks now (Sol's eighth review,
// high: "Undo the billing comment, not the nightly one." took the nightly
// one back; Sol's ninth, finding 7: a negated undo verb started again what
// was taken back, and the sentences after the request were read as part
// of it). A "not" in an undo verb ("do not send") sets nothing aside.
func undoNames(heard string) (named, aside map[string]bool) {
	named, aside = map[string]bool{}, map[string]bool{}
	sentences := undoSentence.Split(heard, -1)
	last := undoLast(sentences)
	for s, sentence := range sentences {
		for _, clause := range undoClause.Split(sentence, -1) {
			t := norm(clause)
			verbs := undoVerb.FindAllStringIndex(t, -1)
			asks := slices.ContainsFunc(verbs, func(m []int) bool { return !undoNegated(t, m) })
			off, at := !asks, 0
			// norm parts words with one space, so each word starts at at.
			for _, word := range strings.Fields(t) {
				p := at
				at += len(word) + 1
				if i := slices.IndexFunc(verbs, func(m []int) bool { return m[0] <= p && p < m[1] }); i >= 0 {
					if asks {
						off = undoNegated(t, verbs[i])
					}
					continue
				}
				switch {
				case nameNegations[word]:
					off = true
				case contentWords(word)[word] && !undoGeneric[word]:
					switch {
					case off:
						aside[stem(word)] = true
					case s == last:
						named[stem(word)] = true
					}
				}
			}
		}
	}
	return named, aside
}

// undoGeneric are the words an undo request may hold that name no write:
// "Take that back.", "Undo the last one, please."
var undoGeneric = map[string]bool{}

// undoKindWords are the words that name a kind of write, and the kinds
// each names: "Undo the comment." names a comment.
var undoKindWords = map[string][]string{
	"comment": {"comment", kindDelete}, "comments": {"comment", kindDelete},
	"message": {"ask_agent", "tell_agent", kindWithdraw}, "messages": {"ask_agent", "tell_agent", kindWithdraw},
	"answer": {"answer_ask"}, "reply": {"answer_ask"}, "option": {"answer_ask"}, "choice": {"answer_ask"},
	"approval": {"review"}, "review": {"review"}, "approve": {"review"}, "changes": {"review"},
	"decline": {"decline_ask"}, "deletion": {kindDelete}, "withdrawal": {kindWithdraw},
}

func init() {
	for _, w := range strings.Fields(`undo cancel take taking back it that this those these them the my last latest newest
		recent most one write please now no wait stop oh oops hey just can you could would will i want wanted to a dont do
		not send post delete withdraw remove retract revert unsend scratch pull actually sorry try again go ahead and okay ok
		then instead thing so yes yeah`) {
		undoGeneric[w] = true
	}
}

// unqualifiedUndo reports whether heard is an undo request that names no
// write but by words that fit kind, the kind of the write it would take:
// a plain undo (plainUndo), "Undo the last one.", "Take that comment
// back." Only such words let the voice's undo call take Sami's newest
// write when his words name no write by its own words (Sol's seventh
// review); "Undo the comment that says hold staging." is not one.
func unqualifiedUndo(heard, kind string) bool {
	if plainUndo(heard) {
		return true
	}
	if asked, _ := undoRequest(heard); !asked {
		return false
	}
	for _, w := range strings.Fields(norm(heard)) {
		if kinds, ok := undoKindWords[w]; ok {
			if !slices.Contains(kinds, kind) {
				return false
			}
			continue
		}
		if !undoGeneric[w] {
			return false
		}
	}
	return true
}

// plainNos are the whole answers a plain no is, as norm gives them.
var plainNos = map[string]bool{
	"no": true, "nope": true, "nah": true, "no no": true, "not yet": true, "no not yet": true, "not now": true,
	"no not now": true, "no thanks": true, "no thank you": true, "no dont": true, "dont": true, "no wait": true,
}

// plainNo reports whether text is a plain no, and nothing else: "No.",
// "Nope.", "No, not yet.", or a plain undo ("Don't send it."). A question
// is not one.
func plainNo(text string) bool {
	if strings.Contains(text, "?") {
		return false
	}
	return plainNos[strings.Join(strings.Fields(norm(text)), " ")] || plainUndo(text)
}

// anyVerbs are the action words of every proposal: a plain yes with no
// proposal waiting may hold any of them ("Yes, approve it.").
var anyVerbs = phrases("answer", "send", "approve", "request changes", "decline", "post", "comment", "delete", "withdraw", "ask", "tell")

// lineEcho reports whether heard is words of one of lines, the program's
// own spoken lines, in order and with nothing else: such a transcript is
// the line come back through the microphone, at any length. The echo check
// (echoOf) judges two words or more, and a program line can be one word
// ("Sent.").
func lineEcho(heard string, lines []string) bool {
	h := wordsOf(heard)
	if len(h) == 0 {
		return false
	}
	for _, l := range lines {
		w := wordsOf(l)
		for k := 0; k+len(h) <= len(w); k++ {
			if slices.Equal(w[k:k+len(h)], h) {
				return true
			}
		}
	}
	return false
}

// echoNegations are words that turn what the voice said around: heard
// words that hold one the voice did not say are Sami's, never its echo.
var echoNegations = map[string]bool{"dont": true, "doesnt": true, "didnt": true, "wont": true, "cant": true, "shouldnt": true,
	"not": true, "no": true, "never": true, "stop": true, "wait": true}

// newNegation reports whether heard holds a negation that said does not
// hold before the same word: one the voice never said, or said about
// something else. "Don't approve the rollout option now" holds "don't
// approve"; "Don't close the tab. Approve the rollout option now" holds
// "don't" only before "close", so the first is Sami's, not its echo. A
// negation that ends the heard words is compared with the word before it.
func newNegation(heard, said string) bool {
	s := strings.Fields(norm(said))
	pairs := map[[2]string]bool{}
	for i := 0; i+1 < len(s); i++ {
		pairs[[2]string{s[i], s[i+1]}] = true
	}
	h := strings.Fields(norm(heard))
	for i, w := range h {
		if !echoNegations[w] {
			continue
		}
		switch {
		case i+1 < len(h):
			if !pairs[[2]string{w, h[i+1]}] {
				return true
			}
		case i > 0:
			if !pairs[[2]string{h[i-1], w}] {
				return true
			}
		case !slices.Contains(s, w):
			return true
		}
	}
	return false
}

// echoOf reports whether heard is the echo of said: two words or more, at
// least echoAt of them in said in order, and no negation said lacks.
func echoOf(heard, said string) (echo bool, share float64) {
	share, words := echoShare(heard, said)
	return words >= 2 && share >= echoAt && !newNegation(heard, said), share
}

// echoRunesPerSecond is how fast the voices speak, in characters of their
// text a second, at the quick end (about 180 words a minute): the words of
// a speech past what its audio played so far holds at this rate have not
// played, so they are not compared for its echo.
const echoRunesPerSecond = 18

// echoRunes is how many characters of a speech's text frames of its audio,
// played, can hold: none when none played. Nothing is added for what the
// page may have played since its last report: a word counts only once the
// reports show its audio played (Sol's finding 15).
func echoRunes(frames int64) int {
	played := time.Duration(max(frames, 0)) * time.Second / SpeakerRate
	return int(played.Seconds() * echoRunesPerSecond)
}

// echoPrefix is the whole words of text (letters, digits and apostrophes)
// that end within its first n characters, with the marks between them,
// and n less the characters text has: what is left of n for the text that
// follows it. A word that n cuts is left out: what played of it is not
// the word.
func echoPrefix(text string, n int) (prefix string, left int) {
	runes := utf8.RuneCountInString(text)
	left = n - runes
	switch {
	case n <= 0:
		return "", left
	case n >= runes:
		return text, left
	}
	end, i, inWord := 0, 0, false
	for at, r := range text {
		if i > n {
			break
		}
		word := unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' || r == '’'
		if inWord && !word {
			end = at
		}
		inWord = word
		i++
	}
	return text[:end], left
}

// stopwords are words too common to name an ask by.
var stopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`the and but for with from its this that these those are was were been does did have has had
		will would should could can shall may might must not yes please okay one two three four five first second third fourth fifth
		last next ask asks option options version versions document documents doc docs issue issues agent agents session about what which
		who why how when where there here then than them they their him his her she you your yours mine our all any some just now also too
		very really want wants think say says said tell told going get got make made let lets know like need needs new old more most
		sami wispr voice dispatch inbox thing things one ones that thats yeah yep sure right okay into onto out over under again only same
		approve approved approves approving accept accepted answer answered answers choose chose chosen pick picked select selected
		reply decline declined reject rejected comment comments note notes add write post posted message messages send sent undo
		cancel stop request requested requests change changes back down mind scratch`) {
		m[w] = true
	}
	return m
}()

// contentWords are text's words that can name a thing: no stopword, no
// number, three letters or more.
func contentWords(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(norm(text)) {
		if len(w) >= 3 && !stopwords[w] && strings.Trim(w, "0123456789") != "" {
			out[w] = true
		}
	}
	return out
}

// stem is a normalized word without the endings that do not change what it
// names: "rollouts" is "rollout", "released" and "releases" are "release".
func stem(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		w = w[:len(w)-3] + "y"
	case len(w) > 5 && strings.HasSuffix(w, "ing"):
		w = w[:len(w)-3]
	case len(w) > 4 && strings.HasSuffix(w, "ed"):
		w = w[:len(w)-2]
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		w = w[:len(w)-1]
	}
	if len(w) > 3 && strings.HasSuffix(w, "e") {
		w = w[:len(w)-1]
	}
	return w
}

// nameStems are the stems of text's words that can name a thing
// (contentWords).
func nameStems(text string) map[string]bool {
	out := map[string]bool{}
	for w := range contentWords(text) {
		out[stem(w)] = true
	}
	return out
}
