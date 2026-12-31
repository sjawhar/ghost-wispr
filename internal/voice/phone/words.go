package phone

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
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

// targetInfo is what a write acts on, as intent holds it against Sami's
// words.
type targetInfo struct {
	// Presented is set when the voice last presented this ask (read_ask,
	// or a speech about it) before Sami's words began.
	Presented bool
	// Names are the ask's issue title and question; for a comment or a
	// message, those of the asks on its issue or by its session.
	Names []string
	// Options are the options an answer chooses.
	Options []chosenOption
	// Proposal is the voice's last speech before Sami's words that he heard
	// to its end: what a "yes" agrees to.
	Proposal string
	// Any skips the target check: undo takes back Sami's own last write.
	Any bool
}

// chosenOption is an option an answer chooses: its number, from 1, and
// label.
type chosenOption struct {
	Number int
	Label  string
}

// actionWords are, for each kind of write, the words that ask for it.
var actionWords = map[string]*regexp.Regexp{
	"approve":         regexp.MustCompile(`\b(?:approv(?:e|es|ed|ing)|accept(?:s|ed|ing)?|sign(?:ed)?(?: it)? off|lgtm|ship it)\b`),
	"request_changes": regexp.MustCompile(`\b(?:request(?:s|ed|ing)? changes?|changes?|reject(?:s|ed|ing)?|send(?: it)? back)\b`),
	"answer":          regexp.MustCompile(`\b(?:answer(?:s|ed|ing)?|option|choose|chose|pick|go with|goes with|select|reply)\b`),
	"decline":         regexp.MustCompile(`\b(?:declin(?:e|es|ed|ing)|turn(?: it| that| this)? down|say no to|reject(?:s|ed|ing)?)\b`),
	"comment":         regexp.MustCompile(`\b(?:comment|note|add|write|post)\b`),
	"message":         regexp.MustCompile(`\b(?:tell|ask|message|let(?: \w+){1,4} know|send)\b`),
	"undo":            regexp.MustCompile(`\b(?:undo|take(?: it| that| this)? back|cancel|never ?mind|scratch that|stop)\b`),
}

// actNegations are the words that, before an action word in its clause,
// say not to do it: "don't approve".
var actNegations = map[string]bool{"dont": true, "doesnt": true, "didnt": true, "wont": true, "cant": true, "shouldnt": true,
	"not": true, "no": true, "never": true, "stop": true}

// determiners before an action word make it a noun: "the ask", "a note".
var determiners = map[string]bool{"the": true, "a": true, "an": true, "this": true, "that": true, "these": true, "those": true,
	"its": true, "his": true, "her": true, "their": true, "my": true, "your": true, "which": true, "what": true, "each": true,
	"every": true, "any": true, "some": true, "no": true, "of": true}

// questionStarts begin a question that asks for information, not a write:
// "what does option two do?", "is it approved?".
var questionStarts = map[string]bool{"what": true, "whats": true, "which": true, "why": true, "how": true, "hows": true, "who": true,
	"whos": true, "whom": true, "whose": true, "when": true, "where": true, "wheres": true}

var auxiliaries = map[string]bool{"is": true, "are": true, "was": true, "were": true, "does": true, "do": true, "did": true,
	"has": true, "have": true, "had": true}

var confirmation = regexp.MustCompile(`\b(?:yes|yeah|yep|yup|do it|go ahead|sure|please)\b`)

// numberNames are the words that name an option's number.
var numberNames = map[int][]string{1: {"1", "one", "first", "1st"}, 2: {"2", "two", "second", "2nd"}, 3: {"3", "three", "third", "3rd"},
	4: {"4", "four", "fourth", "4th"}, 5: {"5", "five", "fifth", "5th"}}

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

// clause is one clause of Sami's words, normalized, and whether it asks
// for information.
type clause struct {
	text     string
	question bool
}

// clauses cuts text at its marks and at "but".
func clauses(text string) []clause {
	var out []clause
	add := func(raw string, mark rune) {
		for _, part := range strings.Split(" "+strings.ToLower(raw)+" ", " but ") {
			t := norm(part)
			if t == "" {
				continue
			}
			first, _, _ := strings.Cut(t, " ")
			out = append(out, clause{text: t, question: questionStarts[first] || mark == '?' && auxiliaries[first]})
		}
	}
	start := 0
	for i, r := range text {
		if strings.ContainsRune(".,;:!?", r) {
			add(text[start:i], r)
			start = i + 1
		}
	}
	add(text[start:], 0)
	return out
}

// findAction reports whether the clauses hold an action word of kind that
// no negation before it in its clause turns around (found), and whether
// they hold one that one does (negated). A question for information holds
// none, unless questions count (a proposal: "Shall I approve it?").
func findAction(cs []clause, re *regexp.Regexp, extra []string, questions bool) (found, negated bool) {
	for _, c := range cs {
		if c.question && !questions {
			continue
		}
		var spans [][]int
		spans = append(spans, re.FindAllStringIndex(c.text, -1)...)
		padded := " " + c.text + " "
		for _, e := range extra {
			if i := strings.Index(padded, " "+e+" "); e != "" && i >= 0 {
				spans = append(spans, []int{i, i + len(e)})
			}
		}
		for _, s := range spans {
			before := strings.Fields(c.text[:s[0]])
			if n := len(before); n > 0 && determiners[before[n-1]] {
				continue // a noun: "the ask", "a note"
			}
			neg := false
			for _, w := range before {
				neg = neg || actNegations[w]
			}
			if neg {
				negated = true
			} else {
				found = true
			}
		}
	}
	return found, negated
}

// actionKind is the kind of action word a write needs: the function, and
// for a review its decision.
func actionKind(kind, decision string) string {
	switch kind {
	case "answer_ask":
		return "answer"
	case "review":
		if strings.HasPrefix(norm(decision), "approve") {
			return "approve"
		}
		return "request_changes"
	case "decline_ask":
		return "decline"
	case "ask_agent", "tell_agent":
		return "message"
	}
	return kind
}

// intent says whether Sami's own words of this turn ask for this write:
// kind is the function, decision a review's decision. The words must hold
// an action word for it with no negation before it in its clause, or be a
// short confirmation ("yes") of the voice's last proposal he heard to its
// end, which holds one. They must name the target, or it must be the ask
// the voice last presented before them; an answer's options must be named
// by number or by a word of their label.
func intent(kind, decision, words string, target *targetInfo) (ok bool, why string) {
	ak := actionKind(kind, decision)
	re := actionWords[ak]
	if re == nil {
		return false, "no write of this kind is known"
	}
	var labels []string
	if ak == "answer" {
		for _, o := range target.Options {
			labels = append(labels, optionNames(o, target.Names)...)
		}
	}
	said := clauses(words)
	found, negated := findAction(said, re, labels, false)
	named := words
	switch {
	case found:
	case negated:
		return false, "Sami's words say not to do it"
	default:
		t := " " + norm(words) + " "
		for w := range actNegations {
			if strings.Contains(t, " "+w+" ") {
				return false, "Sami's words hold a no, not a yes"
			}
		}
		if strings.Contains(t, " wait ") || !confirmation.MatchString(t) {
			return false, "Sami's words do not ask for this write"
		}
		if proposed, _ := findAction(clauses(target.Proposal), re, nil, true); !proposed {
			return false, "Sami said yes, but the voice's last words he heard did not propose this write"
		}
		named = words + " " + target.Proposal
	}
	mine := contentWords(named)
	if !target.Any && !target.Presented {
		shared := false
		for _, n := range target.Names {
			for w := range contentWords(n) {
				shared = shared || mine[w]
			}
		}
		if !shared {
			return false, "Sami's words do not name what it acts on, and it is not the ask the voice last presented to him"
		}
	}
	padded := " " + norm(named) + " "
	for _, o := range target.Options {
		hit := false
		for _, n := range optionNames(o, target.Names) {
			hit = hit || strings.Contains(padded, " "+n+" ")
		}
		if !hit {
			return false, "Sami's words do not name the option " + strconv.Itoa(o.Number) + ", " + o.Label
		}
	}
	return true, ""
}

// optionNames are the words that name option o: its number, its whole
// label, and each word of its label that the ask's own names (its title
// and question) do not hold, so naming the ask does not name the option.
func optionNames(o chosenOption, names []string) []string {
	out := slices.Clone(numberNames[o.Number])
	if l := norm(strings.ReplaceAll(strings.ToLower(o.Label), "(recommended)", "")); l != "" {
		out = append(out, l)
	}
	ask := map[string]bool{}
	for _, n := range names {
		maps.Copy(ask, contentWords(n))
	}
	for w := range contentWords(o.Label) {
		if !ask[w] {
			out = append(out, w)
		}
	}
	return out
}
