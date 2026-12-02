package concierge

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// spokenName is an agent session's title or name as the voice may say it:
// without emoji, their joiners and selectors, or control characters, on one
// line. A title such as "🍓 PI: Deploy the unit" is read aloud as
// "PI: Deploy the unit".
func spokenName(name string) string {
	kept := strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case unicode.IsControl(r),
			unicode.In(r, unicode.So, unicode.Sk, unicode.Cf, unicode.Co, unicode.Cs, unicode.Me, unicode.Variation_Selector),
			r >= 0x1F3FB && r <= 0x1F3FF, // skin tone modifiers
			r == 0xFFFD:
			return -1
		default:
			return r
		}
	}, name)
	return strings.Join(strings.Fields(kept), " ")
}

// titleSeparator is a mark a session's title puts between its parts:
// "Legion architect · INFRA-7", "Worker | INFRA-7", "Worker — notes". A
// hyphen is one only when it stands alone ("Release - notes", "Worker - ",
// "- -", titleParts); one inside a word ("Parser-evals", "INFRA-7") is no
// separator. The voice says none of them.
var titleSeparator = regexp.MustCompile(`[·•‧∙|—–]`)

// titleParts is title's parts apart from their separators: a run of
// separators and spaces is one boundary, and one at either end is none, so
// no separator is left to say. "Worker - - notes" and "Worker · - notes" are
// "Worker" and "notes" (Sol's review of #198, round 2: "Worker - -" was
// said "Worker, -").
func titleParts(title string) []string {
	var parts, words []string
	end := func() {
		if len(words) > 0 {
			parts = append(parts, strings.Join(words, " "))
			words = nil
		}
	}
	for _, field := range strings.Fields(titleSeparator.ReplaceAllString(title, " · ")) {
		if strings.Trim(field, "·-") == "" {
			end()
			continue
		}
		words = append(words, field)
	}
	end()
	return parts
}

// legionRole is the first part of a Legion session's title, "Legion" and its
// role of one or two words: "Legion architect", "Legion merge queue",
// "Legion merge-queue". Legion titles its sessions "Legion <role> · <issue>"
// (pi-legion's legionSessionTitle), a controller "Legion controller ·
// <PROJECT>", and its daemon "Legion daemon · <project>".
var legionRole = regexp.MustCompile(`(?i)^legion\s+([\p{L}-]+(?:\s+[\p{L}-]+)?)$`)

// titleProject is a Dispatch project key standing alone as a part of a title.
var titleProject = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// sessionName is an agent session's title as the voice and its model may say
// it of issue key ("" when it is of no issue). Its words are spokenName's,
// its parts apart from their separators (titleParts) are joined by
// commas, and the issue's own key is left out wherever it stands as a word,
// as the sentence names the issue already (withoutKey). A Legion session's
// title, its role and an issue's key, is the role of that issue, its role's
// words as said: "Legion architect · INFRA-7" is "its architect" of INFRA-7
// and "INFRA-7's architect" of another issue, "Legion merge-queue · INFRA-7"
// "its merge queue"; its role and a project, the project's Legion role:
// "Legion controller · INFRA" is "INFRA's Legion controller". A title that is
// the issue's key alone is "its agent". Live on 2026-11-25 the room heard
// "INFRA-7 is held by Legion architect · INFRA-7".
func sessionName(title, key string) string {
	parts := titleParts(spokenName(title))
	if len(parts) == 2 {
		if role := legionRole.FindStringSubmatch(parts[0]); role != nil {
			said := strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(role[1], "-", " "))), " ")
			named := strings.Trim(parts[1], "()[]{}")
			if issue, err := dispatch.NormalizeIssueKey(named); err == nil {
				if issue == key {
					return "its " + said
				}
				return issue + "'s " + said
			}
			if titleProject.MatchString(named) {
				return strings.ToUpper(named) + "'s Legion " + said
			}
		}
	}
	var kept []string
	for _, part := range parts {
		// The key taken out can leave a separator standing alone:
		// "-(INFRA-17)" is "-" once the key and its brackets go.
		kept = append(kept, titleParts(withoutKey(part, key))...)
	}
	if len(kept) == 0 && len(parts) > 0 {
		return "its agent"
	}
	return strings.Join(kept, ", ")
}

// withoutKey is part with each occurrence of issue key as a word of its own
// ("INFRA-17", "infra-17", "INFRA-17's", "(INFRA-17)"), any case, taken out,
// with the brackets it leaves empty ("Worker (INFRA-17)" is "Worker"), and
// the spaces and the comma, colon or semicolon it leaves at either end gone.
// A key at the part's end takes the preposition before it along ("Worker on
// ABC-12" is "Worker"), which would be left with no object. A key inside a
// longer word ("XINFRA-17", "INFRA-170", "INFRA-17-b") stays.
func withoutKey(part, key string) string {
	if key == "" {
		return part
	}
	quoted := regexp.QuoteMeta(key)
	part = regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}-])(?:(?:on|for|of|about|with|to|at|in|from|by)\s+)?`+quoted+`(?:['’]s)?[\s.,:;!?]*$`).ReplaceAllString(part, "$1")
	own := regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}-])` + quoted + `(?:['’]s)?($|[^\p{L}\p{N}-])`)
	// A match takes the character on each side of the key, so a key right
	// after another is found on the next pass.
	for {
		next := own.ReplaceAllString(part, "$1$2")
		if next == part {
			break
		}
		part = next
	}
	part = emptyBrackets.ReplaceAllString(part, "")
	return strings.TrimFunc(strings.Join(strings.Fields(part), " "), func(r rune) bool {
		return r == ',' || r == ':' || r == ';' || unicode.IsSpace(r)
	})
}

// emptyBrackets are brackets with nothing in them, as a key taken out of
// "(INFRA-17)" leaves them.
var emptyBrackets = regexp.MustCompile(`\(\s*\)|\[\s*\]|\{\s*\}`)

// maxSearchLength is the most Dispatch searches: it refuses a query of more
// than 1000 characters with a 400 (`dispatch search --help`: "2 to 1000
// characters"), which the room would hear as Dispatch out of reach. A
// character there is a UTF-16 unit, and no character takes fewer bytes.
const maxSearchLength = 1000

// withinSearchLength is text cut to what Dispatch searches, after its last
// word that fits, or at the limit for a word longer than it.
func withinSearchLength(text string) string {
	if len(text) <= maxSearchLength {
		return text
	}
	if i := strings.LastIndexByte(text[:maxSearchLength+1], ' '); i > 0 {
		return text[:i]
	}
	cut := text[:maxSearchLength]
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
