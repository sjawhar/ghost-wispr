package phone

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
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

// echoRunesPerSecond is how fast the voices speak, in characters of their
// text a second, at the quick end (about 180 words a minute): the words of
// a speech past what its audio played so far holds at this rate have not
// played, so they are not compared for its echo.
const echoRunesPerSecond = 18

// echoReportLag is how much more than its last report the page may have
// played: it reports every 50 ms, over the network.
const echoReportLag = 250 * time.Millisecond

// echoRunes is how many characters of a speech's text frames of its audio,
// played, can hold.
func echoRunes(frames int64) int {
	played := time.Duration(max(frames, 0)) * time.Second / SpeakerRate
	return int((played + echoReportLag).Seconds() * echoRunesPerSecond)
}

// echoPrefix is the words of text that begin within its first n
// characters (all of a word that n cuts), and n less the characters text
// has: what is left of n for the text that follows it.
func echoPrefix(text string, n int) (prefix string, left int) {
	runes := utf8.RuneCountInString(text)
	left = n - runes
	switch {
	case n <= 0:
		return "", left
	case n >= runes:
		return text, left
	}
	i := 0
	for at := range text {
		if i == n {
			end := strings.IndexFunc(text[at:], unicode.IsSpace)
			if end < 0 {
				return text, left
			}
			return text[:at+end], left
		}
		i++
	}
	return text, left
}

// targetInfo is what a write acts on, as intent holds it against Sami's
// words.
type targetInfo struct {
	// Presented is set when the voice last presented this ask (a speech
	// Sami heard about it, or one that carried its read_ask) before Sami's
	// words began.
	Presented bool
	// Names are what the target is named by: the ask's issue title,
	// question and documents; for a comment or a message, those of the asks
	// on its issue or by its session.
	Names []string
	// Others are the names of each other target a write of the kind could
	// have: Sami's words must name the target better than every one.
	Others [][]string
	// Options are the options an answer chooses.
	Options []chosenOption
	// Text is what a comment or a message sends: it must be Sami's own
	// words for it, or a read-back of it he heard and said yes to.
	Text string
	// Proposal is the voice's last speech before Sami's words that he heard
	// to its end: what a "yes" agrees to.
	Proposal string
	// Any skips the target check: undo resolves its own (Authorize).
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

// questionOpeners begin a clause that asks, with or without a question mark
// in the transcript: "what does option two do", "can you tell me what the
// agent said", "could you approve it", "is it approved". A question asks
// for information or for the voice's view, never for a write: the voice
// asks back, and Sami's yes to that is the request.
var questionOpeners = map[string]bool{"what": true, "whats": true, "which": true, "why": true, "how": true, "hows": true, "who": true,
	"whos": true, "whom": true, "whose": true, "when": true, "where": true, "wheres": true, "whether": true,
	"can": true, "could": true, "would": true, "will": true, "should": true, "shall": true, "may": true, "might": true, "must": true,
	"does": true, "did": true, "is": true, "are": true, "was": true, "were": true, "am": true, "has": true, "have": true, "had": true,
	"cant": true, "couldnt": true, "wouldnt": true, "shouldnt": true, "isnt": true, "arent": true, "wasnt": true, "werent": true,
	"hasnt": true, "havent": true, "doesnt": true, "didnt": true}

// doAsks are the words after "do" that make it a question ("do you think
// so", "do the checks pass"), not a request ("do it", "do approve it").
var doAsks = map[string]bool{"you": true, "we": true, "i": true, "they": true, "he": true, "she": true, "the": true, "a": true,
	"an": true, "any": true, "these": true, "those": true, "our": true, "my": true, "your": true, "their": true, "its": true}

// leadWords are words a clause can begin with before what it says: "so
// can you approve it", "okay, what's next".
var leadWords = map[string]bool{"so": true, "and": true, "ok": true, "okay": true, "um": true, "uh": true, "hmm": true, "oh": true,
	"well": true, "hey": true, "wispr": true, "please": true, "actually": true, "also": true, "then": true, "now": true,
	"alright": true, "right": true, "yeah": true, "yes": true, "sorry": true}

// asks reports whether a clause of words, cut at mark, asks a question.
func asks(words []string, mark rune) bool {
	if mark == '?' {
		return true
	}
	i := 0
	for i < len(words)-1 && leadWords[words[i]] {
		i++
	}
	if i >= len(words) {
		return false
	}
	if words[i] == "do" {
		return i+1 < len(words) && doAsks[words[i+1]]
	}
	return questionOpeners[words[i]]
}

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

// nameScore is how many of the stems of names said holds.
func nameScore(said map[string]bool, names []string) int {
	n := 0
	for w := range nameStems(strings.Join(names, " ")) {
		if said[w] {
			n++
		}
	}
	return n
}

// distinct reports whether text names a target by its names: by two of
// their words or more, and by more than it names any target of others (ok);
// whether it names one of others so instead (other); and whether it names
// any of them at all (named). One word never names a target.
func distinct(text string, names []string, others [][]string) (ok, other, named bool) {
	said := nameStems(text)
	n, best := nameScore(said, names), 0
	for _, o := range others {
		best = max(best, nameScore(said, o))
	}
	return n >= 2 && n > best, best >= 2 && best > n, n > 0 || best > 0
}

// clause is one clause of Sami's words: its words normalized, where they
// begin in the clauses joined (joinClauses), and whether it asks a
// question.
type clause struct {
	text     string
	start    int
	question bool
}

// clauseMarks end a clause: "approve it… no wait, cancel that" is three.
const clauseMarks = ".,;:!?…—–"

// clauseJoin joins clauses: no name or phrase runs across it.
const clauseJoin = " . "

// clauses cuts text at its marks and at "but".
func clauses(text string) []clause {
	var out []clause
	at := 0
	add := func(raw string, mark rune) {
		for _, part := range strings.Split(" "+strings.ToLower(raw)+" ", " but ") {
			t := norm(part)
			if t == "" {
				continue
			}
			out = append(out, clause{text: t, start: at, question: asks(strings.Fields(t), mark)})
			at += len(t) + len(clauseJoin)
		}
	}
	start := 0
	for i, r := range text {
		if strings.ContainsRune(clauseMarks, r) {
			add(text[start:i], r)
			start = i + utf8.RuneLen(r)
		}
	}
	add(text[start:], 0)
	return out
}

// joinClauses is the clauses' words joined, each where its start says.
func joinClauses(cs []clause) string {
	parts := make([]string, len(cs))
	for i := range cs {
		parts[i] = cs[i].text
	}
	return strings.Join(parts, clauseJoin)
}

// retractCore are the words that take back what came before them, as a
// clause of their own: "no", "wait", "never mind", "actually, don't",
// "hold on", "cancel that". retractWords go with them in such a clause.
var retractCore = map[string]bool{"no": true, "nope": true, "wait": true, "dont": true, "not": true, "never": true, "nevermind": true,
	"mind": true, "cancel": true, "scratch": true, "forget": true, "hold": true, "hang": true, "stop": true, "undo": true}

var retractWords = map[string]bool{"that": true, "it": true, "this": true, "on": true, "off": true, "about": true, "back": true,
	"take": true, "actually": true, "sorry": true, "oh": true, "um": true, "uh": true, "hmm": true, "please": true, "do": true,
	"yet": true, "now": true, "a": true, "minute": true, "sec": true, "moment": true, "ok": true, "okay": true, "so": true,
	"well": true, "i": true, "changed": true, "my": true, "lets": true, "let": true, "us": true, "keep": true, "leave": true,
	"as": true, "is": true, "go": true}

// retracts reports whether a clause of words takes back what came before
// it: each is a retraction's word or goes with one, and one takes back.
func retracts(words []string) bool {
	core := false
	for _, w := range words {
		switch {
		case retractCore[w]:
			core = true
		case !retractWords[w]:
			return false
		}
	}
	return core
}

// retractPhrase takes back what came before it within a clause, for a
// write that sends no words of Sami's (an answer's choice, a verdict):
// "approve it no wait cancel that".
var retractPhrase = regexp.MustCompile(`\b(?:no wait|wait no|never ?mind|cancel (?:that|it|this)|scratch that|forget (?:it|that)|hold on|hang on|actually (?:no|dont|not)|on second thought|changed my mind|dont do (?:it|that))\b`)

// event is a place in Sami's words that asks for a write of a kind (yes)
// or takes it back (not yes): from at to end in the joined clauses.
type event struct {
	at, end int
	yes     bool
}

// mentions are the places in clause c where an action word of kind ak (re,
// or one of extra) asks for its write, each with whether a negation before
// it in the clause turns it around. A noun ("the note") is none, nor, for
// Sami's words (not proposal), a message word asked of the voice ("tell
// me").
func mentions(c *clause, ak string, re *regexp.Regexp, extra []string, proposal bool) (spans [][]int, negated []bool) {
	found := re.FindAllStringIndex(c.text, -1)
	padded := " " + c.text + " "
	for _, e := range extra {
		if e == "" {
			continue
		}
		for from := 0; ; {
			j := strings.Index(padded[from:], " "+e+" ")
			if j < 0 {
				break
			}
			found = append(found, []int{from + j, from + j + len(e)})
			from += j + 1
		}
	}
	for _, s := range found {
		before := strings.Fields(c.text[:s[0]])
		if n := len(before); n > 0 && determiners[before[n-1]] {
			continue // a noun: "the ask", "a note"
		}
		if ak == "message" && !proposal && toSelf(c.text[s[0]:s[1]], c.text[s[1]:]) {
			continue // "tell me", "let me know": asked of the voice
		}
		neg := false
		for _, w := range before {
			neg = neg || actNegations[w]
		}
		spans, negated = append(spans, s), append(negated, neg)
	}
	return spans, negated
}

// events are, in order, the places in clauses cs that ask for a write of
// kind ak, by its action words re and extra (an answer's option names), or
// that take it back: an action word with a negation before it in its
// clause, a clause of retraction words, and for a write that sends no
// words of Sami's a retraction phrase. A question asks for no write, but a
// negation or a retraction in it still takes back. For proposal, the
// voice's own words, a question asks ("Shall I approve it?") and nothing
// takes back.
func events(cs []clause, ak string, re *regexp.Regexp, extra []string, proposal bool) []event {
	var out []event
	for i := range cs {
		c := &cs[i]
		spans, negated := mentions(c, ak, re, extra, proposal)
		for k, s := range spans {
			switch {
			case negated[k]:
				out = append(out, event{at: c.start + s[0], end: c.start + s[1]})
			case !c.question || proposal:
				out = append(out, event{at: c.start + s[0], end: c.start + s[1], yes: true})
			}
		}
		if proposal {
			continue
		}
		if len(spans) == 0 && retracts(strings.Fields(c.text)) && (!sendsWords(ak) || takesBack(cs, i)) {
			out = append(out, event{at: c.start, end: c.start + len(c.text)})
		}
		if !sendsWords(ak) && ak != "undo" {
			for _, s := range retractPhrase.FindAllStringIndex(c.text, -1) {
				out = append(out, event{at: c.start + s[0], end: c.start + s[1]})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b event) int { return a.at - b.at })
	return out
}

// sendsWords reports whether a write of kind ak sends Sami's own words, in
// which "no" can be what he says: a comment or a message.
func sendsWords(ak string) bool { return ak == "comment" || ak == "message" }

// takesBack reports whether retraction clause cs[i], among words a comment
// or a message sends, takes back what came before it: nothing but
// retractions follow it, or a request for a write does ("no wait, tell it
// to rebase"). Else it is part of the text ("tell the agent: no, don't
// merge").
func takesBack(cs []clause, i int) bool {
	trailing := true
	for j := i + 1; j < len(cs); j++ {
		c := &cs[j]
		for _, k := range otherWrites {
			if _, negated := mentions(c, k, actionWords[k], nil, false); !c.question && slices.Contains(negated, false) {
				return true
			}
		}
		trailing = trailing && retracts(strings.Fields(c.text))
	}
	return trailing
}

// toSelf reports whether a message's action word, with the words after it,
// asks something of the voice, not of an agent: "tell me", "ask us", "let
// me know".
func toSelf(word, after string) bool {
	if f := strings.Fields(word); len(f) > 1 && f[0] == "let" {
		return f[1] == "me" || f[1] == "us"
	}
	next, _, _ := strings.Cut(strings.TrimSpace(after), " ")
	return next == "me" || next == "us"
}

// proposes reports whether the voice's words propose a write of kind ak.
func proposes(text, ak string, re *regexp.Regexp) bool {
	for _, e := range events(clauses(text), ak, re, nil, true) {
		if e.yes {
			return true
		}
	}
	return false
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

// whyUnbound is intent's refusal of a comment or a message whose text is
// not Sami's: the voice is told to read it back to him.
const whyUnbound = "the text is not Sami's own words for it, and he has not said yes to it read back to him word for word"

// intent says whether Sami's own words of this turn ask for this write:
// kind is the function, decision a review's decision. His last words about
// it decide: an action word for it with no negation before it, not in a
// question, and nothing after it that takes it back ("actually, don't",
// "no wait, cancel that", "never mind"); or, with no such word, a short
// confirmation ("yes") of the voice's last proposal he heard to its end,
// which proposes it. His words must name the target by two words or more,
// better than any other target, or it must be the ask the voice last
// presented before them, and name no other; an answer's options must be
// named; and a comment's or a message's text must be his own words for it,
// or the voice's read-back of it that he said yes to.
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
	cs := clauses(words)
	evs := events(cs, ak, re, labels, false)
	joined := joinClauses(cs)
	// rest is what Sami said after his last words against the write: it
	// says what the write is on, and what it says.
	rest := joined
	for i := len(evs) - 1; i >= 0; i-- {
		if !evs[i].yes {
			rest = joined[evs[i].end:]
			break
		}
	}
	padded := " " + norm(words) + " "
	yes := confirmation.MatchString(padded) && proposes(target.Proposal, ak, re)
	switch {
	case len(evs) > 0 && evs[len(evs)-1].yes:
	case len(evs) > 0:
		return false, "Sami's last words about it take it back, or say not to do it"
	default:
		for w := range actNegations {
			if strings.Contains(padded, " "+w+" ") {
				return false, "Sami's words hold a no, not a yes"
			}
		}
		question := false
		for i := range cs {
			question = question || cs[i].question
		}
		if question || strings.Contains(padded, " wait ") || !confirmation.MatchString(padded) {
			return false, "Sami's words do not ask for this write"
		}
		if !yes {
			return false, "Sami said yes, but the voice's last words he heard did not propose this write"
		}
	}
	said, all := rest, joined
	if yes {
		proposal := clauseJoin + joinClauses(clauses(target.Proposal))
		said, all = said+proposal, all+proposal
	}
	if !target.Any {
		hit, other, named := distinct(said, target.Names, target.Others)
		if !named {
			// His last words name nothing: his earlier ones may.
			hit, other, _ = distinct(all, target.Names, target.Others)
		}
		switch {
		case other:
			return false, "Sami's words name another ask than the one this write acts on"
		case hit, target.Presented:
		default:
			return false, "Sami's words do not name what it acts on by two words or more that no other ask holds as well, and it is not the ask the voice last presented to him"
		}
	}
	for _, o := range target.Options {
		if !optionNamed(said, o, target.Names) {
			return false, "Sami's words do not name the option " + strconv.Itoa(o.Number) + ", " + o.Label
		}
	}
	if target.Text != "" && !boundText(target.Text, rest, target.Proposal, ak, re) {
		return false, whyUnbound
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

// numberLeads are the words before a number that make it an option's:
// "option two", "the second", "go with two"; "." is a clause's start.
var numberLeads = map[string]bool{"option": true, "number": true, "choice": true, "the": true, "pick": true, "choose": true,
	"select": true, "answer": true, "with": true, "take": true, ".": true}

// optionNamed reports whether text, normalized clauses, names option o of
// an ask named names: by its label, by a word of it the ask's names do not
// hold, or by its number after a word that makes it an option's, or alone
// ("Two."). "the hosted query one" names no option one.
func optionNamed(text string, o chosenOption, names []string) bool {
	padded := " " + text + " "
	toks := strings.Fields(clauseJoin + text + clauseJoin)
	for _, n := range optionNames(o, names) {
		if !slices.Contains(numberNames[o.Number], n) {
			if strings.Contains(padded, " "+n+" ") {
				return true
			}
			continue
		}
		for i := 1; i+1 < len(toks); i++ {
			prev, next := toks[i-1], toks[i+1]
			if toks[i] == n && numberLeads[prev] && (prev != "." || next == "." || next == "please") {
				return true
			}
		}
	}
	return false
}

// textFillers are words a comment or a message may hold that Sami need not
// have said: articles, pronouns, the words that carry a message ("tell",
// "say") and politeness.
var textFillers = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`the a an and or but to of for in on at by with from about into onto as so if then than also
		just too very this that these those it its is are was were be been being am im i me my mine you your youre yours we our us
		he him his she her they them their there here please thanks thank hi hello hey sami agent wispr can could would should will
		shall may might must do does did have has had say says said tell told ask asked asks let lets know ok okay yes sure what
		which who when where why how all any some one ive id ill hes shes theyre whats thats theres go get got`) {
		m[w] = true
	}
	return m
}()

// negations turn words around: a text holds one exactly when Sami's words
// for it do.
var negations = map[string]bool{"no": true, "not": true, "never": true, "dont": true, "doesnt": true, "didnt": true, "wont": true,
	"cant": true, "cannot": true, "shouldnt": true, "isnt": true, "arent": true, "wasnt": true, "werent": true, "without": true,
	"nothing": true, "none": true, "neither": true, "nor": true}

// numberDigits are number words as digits: Sami says "seven", a text "7".
var numberDigits = map[string]string{"zero": "0", "one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6",
	"seven": "7", "eight": "8", "nine": "9", "ten": "10", "eleven": "11", "twelve": "12", "thirteen": "13", "fourteen": "14",
	"fifteen": "15", "sixteen": "16", "seventeen": "17", "eighteen": "18", "nineteen": "19", "twenty": "20", "thirty": "30",
	"forty": "40", "fifty": "50", "sixty": "60", "seventy": "70", "eighty": "80", "ninety": "90", "hundred": "100"}

// canon is a normalized word as boundText compares it: a number as
// digits, else its stem.
func canon(w string) string {
	if d, ok := numberDigits[w]; ok {
		return d
	}
	return stem(w)
}

// boundText reports whether text, what a comment or a message of kind ak
// sends, is Sami's: the voice read it back to him word for word in its
// last words he heard, which proposed the write (he has said yes to it, or
// asked for it, after them); or each of its words but fillers is one of
// his (a word's ending and a number's form aside) and it holds a negation
// exactly when his words do.
func boundText(text, words, proposal, ak string, re *regexp.Regexp) bool {
	t := norm(text)
	if t == "" {
		return true
	}
	if strings.Contains(" "+norm(proposal)+" ", " "+t+" ") && proposes(proposal, ak, re) {
		return true
	}
	his, hisNeg := map[string]bool{}, false
	for _, w := range strings.Fields(norm(words)) {
		his[canon(w)] = true
		hisNeg = hisNeg || negations[w]
	}
	neg := false
	for _, w := range strings.Fields(t) {
		switch {
		case negations[w]:
			neg = true
		case textFillers[w]:
		case !his[canon(w)]:
			return false
		}
	}
	return neg == hisNeg
}

// actNoun names a kind of write as a noun after a determiner: "the
// answer", "my comment", "that last message".
var actNoun = regexp.MustCompile(`\b(?:the|that|this|my|your|last|latest|those|these)\s+(?:last\s+|latest\s+)?(answer|choice|approval|review|verdict|decline|comment|note|message)s?\b`)

// nounKinds are the writes' kinds (the function that queued a write, or a
// comment's or a message's act kind) each noun of actNoun names.
var nounKinds = map[string]string{"answer": "answer_ask", "choice": "answer_ask", "approval": "review", "review": "review",
	"verdict": "review", "decline": "decline_ask", "comment": "comment", "note": "comment", "message": "message"}

// actKinds are the kinds of write Sami's words name as nouns.
func actKinds(words string) map[string]bool {
	out := map[string]bool{}
	for _, m := range actNoun.FindAllStringSubmatch(norm(words), -1) {
		out[nounKinds[m[1]]] = true
	}
	return out
}

// otherWrites are the kinds of action word of every write but undo.
var otherWrites = []string{"approve", "request_changes", "answer", "decline", "comment", "message"}

// asksBeforeUndo reports whether Sami's words ask for a write of another
// kind before they first ask for an undo: "approve it… no wait, cancel
// that" takes back the approval it began with.
func asksBeforeUndo(words string) bool {
	cs := clauses(words)
	first := -1
	for _, e := range events(cs, "undo", actionWords["undo"], nil, false) {
		if e.yes {
			first = e.at
			break
		}
	}
	if first < 0 {
		return false
	}
	for _, k := range otherWrites {
		for _, e := range events(cs, k, actionWords[k], nil, false) {
			if e.yes && e.at < first {
				return true
			}
		}
	}
	return false
}
