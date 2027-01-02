// Package prtext reads what the text of a pull request names for its attribution to a Dispatch
// issue: the issue keys a text names (Keys), its `Dispatch:` trailer lines (TrailerLines) and the
// keys they name (TrailerKeys), and the GitHub issues a body cites (CitedIssues). The Envoy
// listener reads a pull request body's inputs whole (ReadBody) before it cuts the body for its
// envelope, and Dispatch's attribution reads them with the same functions, from the whole body or
// from the inputs an envelope carries (ParseBodyInputs). Version names what these functions read,
// and an input of another version reads as none (ParseBodyInputs), so a listener and a Dispatch
// that parse differently never combine their readings.
//
// It imports nothing of Dispatch, since the webhook receiver links the listener's normalizer
// (package contracts), which reads bodies with it.
//
// Every reading that finds nothing answers an empty list, never nil: Dispatch stores a nil input as
// one it never read.
package prtext

import (
	"cmp"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/sjawhar/envoy/internal/contracts/keyshape"
)

// Version is the version of what Keys, TrailerLines, TrailerKeys and CitedIssues read. A change to
// what any of them answers for some text raises it, so inputs read by another version, which an
// envelope carries (BodyInputs) or Dispatch stores, read as none.
const Version = 1

var issueKey = regexp.MustCompile(`\b` + keyshape.IssueKeyShape + `\b`)

var dispatchTrailer = regexp.MustCompile(`(?im)^[ \t]*dispatch:[ \t]+(.*)$`)

type firstSeen struct {
	list []string
	seen map[string]struct{}
}

func newFirstSeen() *firstSeen {
	return &firstSeen{list: []string{}, seen: map[string]struct{}{}}
}

func (s *firstSeen) add(values ...string) {
	for _, value := range values {
		if _, held := s.seen[value]; held {
			continue
		}
		s.seen[value] = struct{}{}
		s.list = append(s.list, value)
	}
}

// Keys is the issue keys texts name, in the order they first appear.
func Keys(texts ...string) []string {
	keys := newFirstSeen()
	for _, text := range texts {
		keys.add(issueKey.FindAllString(text, -1)...)
	}
	return keys.list
}

// IsKey reports whether text is one issue key and nothing else.
func IsKey(text string) bool {
	return text != "" && issueKey.FindString(text) == text
}

// TrailerLines is each `Dispatch:` trailer line of text, whole, in order: a line that starts,
// after spaces or tabs, with `dispatch:` in any case, then a space or a tab.
func TrailerLines(text string) []string {
	return append([]string{}, dispatchTrailer.FindAllString(text, -1)...)
}

// TrailerKeys is the issue keys the `Dispatch:` trailer lines of texts name, in the order they
// first appear.
func TrailerKeys(texts ...string) []string {
	keys := newFirstSeen()
	for _, text := range texts {
		for _, line := range dispatchTrailer.FindAllStringSubmatch(text, -1) {
			keys.add(issueKey.FindAllString(line[1], -1)...)
		}
	}
	return keys.list
}

// TrailerNaming is the first `Dispatch:` trailer line of text that names key, trimmed of spaces,
// tabs and carriage returns at its ends, and "" where none does.
func TrailerNaming(text, key string) string {
	for _, match := range dispatchTrailer.FindAllStringSubmatch(text, -1) {
		if slices.Contains(issueKey.FindAllString(match[1], -1), key) {
			return strings.Trim(match[0], " \t\r")
		}
	}
	return ""
}

// Body is a text CitedIssues reads.
type Body struct {
	text  string
	reads bodyReads
}

// NewBody is text as CitedIssues reads it.
func NewBody(text string) Body {
	return Body{text: text}
}

func (b Body) find(re *regexp.Regexp) [][]int {
	b.reads.pass()
	return re.FindAllStringSubmatchIndex(b.text, -1)
}

func (b Body) span(from, to int) string {
	b.reads.span(to - from)
	return b.text[from:to]
}

var (
	githubIssuePath     = regexp.MustCompile(`/([\w.-]+)/([\w.-]+)/issues/([1-9][0-9]*)\b`)
	githubBareReference = regexp.MustCompile(`(?:^|[^\w&/#])#([1-9][0-9]{1,5})\b`)
)

const (
	maxHostName   = 253
	citationReach = 2*maxHostName + 1
)

// CitedIssues is the URL of each GitHub issue body cites, in the order the body cites them: each
// path of a github.com URL to an issue, and each bare #N, an issue of repo.
func CitedIssues(repo string, body Body) []string {
	type citation struct {
		at  int
		url string
	}
	citations := []citation{}
	for _, match := range body.find(githubIssuePath) {
		from := max(0, match[0]-citationReach)
		if !citesGitHubIssue(body.span(from, match[1]), match[0]-from) {
			continue
		}
		citations = append(citations, citation{match[0], "https://github.com/" + body.span(match[2], match[3]) + "/" + body.span(match[4], match[5]) + "/issues/" + body.span(match[6], match[7])})
	}
	for _, match := range body.find(githubBareReference) {
		citations = append(citations, citation{match[2], "https://github.com/" + repo + "/issues/" + body.span(match[2], match[3])})
	}
	slices.SortStableFunc(citations, func(a, b citation) int { return cmp.Compare(a.at, b.at) })
	urls := newFirstSeen()
	for _, c := range citations {
		urls.add(c.url)
	}
	return urls.list
}

func citesGitHubIssue(text string, pathAt int) bool {
	host := authorityBefore(text, pathAt)
	if host < 0 {
		return false
	}
	parsed, err := url.Parse("//" + text[host:])
	return err == nil && strings.EqualFold(parsed.Hostname(), "github.com") &&
		parsed.EscapedPath() == text[pathAt:]
}

func authorityBefore(body string, pathAt int) int {
	at := pathAt
	digits := at
	for digits > 0 && at-digits < maxHostName && isDigitByte(body[digits-1]) {
		digits--
	}
	if digits < at && digits > 0 && body[digits-1] == ':' {
		at = digits - 1
	}
	start := at
	for start > 0 && at-start < maxHostName && isHostByte(body[start-1]) {
		start--
	}
	if start == at || at-start >= maxHostName {
		return -1
	}
	return start
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

func isHostByte(b byte) bool {
	return isDigitByte(b) || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '.' || b == '-'
}

// BodyInputs is what a pull request body gives its attribution, as ReadBody reads it: the issue
// keys it names (Keys), the GitHub issues it cites (CitedIssues) and its `Dispatch:` trailer lines
// (TrailerLines), read by Version. The trailer lines stand in for the body wherever the
// attribution reads a trailer's text, its keys (TrailerKeys), the line that names a key
// (TrailerNaming) and the merge bot's claim, since every one of those reads the trailer lines
// alone.
type BodyInputs struct {
	Version  int      `json:"version"`
	Keys     []string `json:"keys"`
	Cites    []string `json:"cites"`
	Trailers []string `json:"trailers"`
}

// ReadBody reads the attribution inputs of body, the body of a pull request of repo.
func ReadBody(repo, body string) BodyInputs {
	return BodyInputs{Version: Version, Keys: Keys(body), Cites: CitedIssues(repo, NewBody(body)), Trailers: TrailerLines(body)}
}

// Encode is b as an envelope carries it: a JSON object of its version and the three lists,
// `version`, `keys`, `cites` and `trailers`, each list present, empty or not.
func (b BodyInputs) Encode() string {
	encoded, _ := json.Marshal(b)
	return string(encoded)
}

// ParseBodyInputs is the BodyInputs text encodes (Encode), and false where text is not such an
// object of this build's Version with all three lists, so a caller reads no inputs from it
// rather than partial ones or ones another parser read.
func ParseBodyInputs(text string) (BodyInputs, bool) {
	var b BodyInputs
	if json.Unmarshal([]byte(text), &b) != nil || b.Version != Version || b.Keys == nil || b.Cites == nil || b.Trailers == nil {
		return BodyInputs{}, false
	}
	return b, true
}
