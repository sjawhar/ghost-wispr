package phone

import (
	"regexp"
	"slices"
	"strings"
)

// norm is text as the phone compares it: lower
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

// plainWords are words that say nothing of what a sentence is on.
var plainWords = strings.Fields("about after again agent also and any are but can check could did does for from get got had has have here hold how into its just let look may more not now okay one our out please said sami say says she should some sure tell than that the their them then there they this told was wait were what when which who will with would yes you your")

// speaksOf reports whether said is on about: whether it holds two of its
// words that say something, or the one it has.
func speaksOf(said, about string) bool {
	on := func(text string) []string {
		words := strings.Fields(norm(text))
		slices.Sort(words)
		return slices.DeleteFunc(slices.Compact(words), func(w string) bool { return len(w) < 3 || slices.Contains(plainWords, w) })
	}
	words, n := on(said), 0
	all := on(about)
	for _, t := range all {
		if slices.ContainsFunc(words, func(w string) bool { return sameWord(w, t) }) {
			n++
		}
	}
	return n >= min(2, len(all))
}
