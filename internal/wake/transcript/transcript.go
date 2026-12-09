// Package transcript finds Wispr's wake phrase in the live transcript.
//
// People address Wispr plainly ("Wispr, what is happening with …?"), so the
// rule is recognition of the phrase at the start of a sentence, never
// guessing whom a sentence addresses: "I will whisper it to you" is not a
// call.
package transcript

import (
	"slices"
	"strings"
	"unicode"
)

// Deepgram's limits on keyterms for one live request.
const (
	MaxKeyterms      = 100
	MaxKeytermTokens = 500
)

// Match is a wake phrase heard at the start of a sentence.
type Match struct {
	Phrase string // the configured phrase, as written in the configuration
	Rest   string // the words after it, as Deepgram wrote them
}

// Detector finds the wake phrase in transcript text.
type Detector struct {
	phrases []phrase // longest first, so "Ghost Wispr" wins over "Wispr"
}

type phrase struct {
	text  string
	words []string // normalised
}

// openers are words a call may start with before the phrase. "high" is how Deepgram writes the
// greeting "Hi" (the office Pi's transcript run of 2026-12-08, dispatch://INFRA-7461).
var openers = map[string]bool{"hey": true, "hi": true, "high": true, "ok": true, "okay": true, "so": true, "um": true, "uh": true, "and": true}

// addressOpeners are the openers that address someone: after one, a sound-alike spelling that
// closes its sentence ("Hey, Whisper.") is said to Wispr, so it is a call whatever follows
// (dispatch://INFRA-4592 R4). Without one, "Whisper." needs a call word next: the office's
// "Whisper. No. Oh, yeah," of 2026-11-27 was no call.
var addressOpeners = map[string]bool{"hey": true, "hi": true, "high": true, "ok": true, "okay": true}

// soundsLike lists the spellings Deepgram gives the name when it does not
// write it as configured, "Lispr" among them on 2026-11-21. They count only
// when the word ends in a comma or the text ends, a question or request word
// follows, or it closes its sentence after an opener that addresses someone
// ("Hey, Whisper."), since "whisper" is also an ordinary word. "Mister" and
// the like, which Deepgram also wrote for the name, are a person's address
// and never count.
var soundsLike = map[string][]string{
	"wispr": {"whisper", "wisper", "whispr", "wispa", "whispa", "lispr"},
}

// commaOnly are the spellings of soundsLike that count only before a comma
// or at the end of the text, not before a call word: "Lispr, go ahead" is a
// call, but "Lispr is what the transcript printed" talks about the word.
var commaOnly = map[string]bool{"lispr": true}

// keytermsLike are the words a wake phrase is sent with as Deepgram
// keyterms, right after it, in room the phrases and keys leave (Keyterms):
// Nova-3 knows how "Whisper" sounds, and not the spelling "Wispr", which it
// heard as "Mister", "Miss Burr" and "Lispr".
var keytermsLike = map[string]string{"wispr": "Whisper"}

// callWords may follow a sound-alike spelling of the name in a call: the words a question puts
// first, and the verbs of the requests Wispr takes, with "summarizing" and "summarising", as
// Deepgram writes "summarize infra" (the run of 2026-12-08).
var callWords = map[string]bool{
	"what": true, "what's": true, "whats": true, "who": true, "who's": true, "where": true, "when": true,
	"why": true, "how": true, "is": true, "are": true, "can": true, "could": true, "would": true, "will": true,
	"tell": true, "go": true, "stop": true, "please": true, "do": true, "does": true, "did": true,
	"any": true, "give": true, "read": true, "ask": true, "find": true, "be": true, "never": true,
	"which": true, "has": true, "have": true, "should": true, "summarize": true, "summarise": true,
	"summarizing": true, "summarising": true,
	"remind": true, "list": true, "check": true, "note": true, "post": true, "send": true, "show": true,
}

// New returns a Detector for phrases, such as "Wispr" and "Ghost Wispr".
func New(phrases []string) *Detector {
	d := &Detector{}
	for _, p := range phrases {
		words := strings.Fields(p)
		norm := make([]string, 0, len(words))
		for _, w := range words {
			if n := normalise(w); n != "" {
				norm = append(norm, n)
			}
		}
		if len(norm) > 0 {
			d.phrases = append(d.phrases, phrase{text: strings.TrimSpace(p), words: norm})
		}
	}
	// Longest first; stable for equal lengths, so configuration order wins.
	slices.SortStableFunc(d.phrases, func(a, b phrase) int { return len(b.words) - len(a.words) })
	return d
}

// Find returns the first wake phrase that opens a sentence of text, after at
// most one opener such as "hey": "Hey, Wispr, go ahead" is a call, and "Yes,
// so, Wispr, go ahead" is none. Every command and every question needs the
// name at the sentence's start (dispatch://INFRA-4592 R11).
func (d *Detector) Find(text string) (Match, bool) {
	tokens := strings.Fields(text)
	sentenceStart := true
	for i := range tokens {
		start := sentenceStart
		sentenceStart = endsSentence(tokens[i])
		if !start {
			continue
		}
		at, addressed := i, false
		if openers[normalise(tokens[i])] && !endsSentence(tokens[i]) && i+1 < len(tokens) {
			at, addressed = i+1, addressOpeners[normalise(tokens[i])]
		}
		if m, ok := d.matchAt(tokens, at, addressed); ok {
			return m, true
		}
	}
	return Match{}, false
}

// matchAt matches a phrase starting at tokens[at]; addressed is whether an
// opener that addresses someone comes right before it (addressOpeners).
func (d *Detector) matchAt(tokens []string, at int, addressed bool) (Match, bool) {
	for _, p := range d.phrases {
		if at+len(p.words) > len(tokens) {
			continue
		}
		exact, ok, strict := true, true, false
		for k, want := range p.words {
			got := normalise(tokens[at+k])
			if got == want {
				continue
			}
			if !soundsLikeWord(got, want) {
				ok = false
				break
			}
			exact, strict = false, strict || commaOnly[got]
		}
		if !ok {
			continue
		}
		last := at + len(p.words) - 1
		rest := tokens[last+1:]
		switch {
		case exact:
		case strict && !strings.HasSuffix(tokens[last], ",") && len(rest) > 0:
			continue
		case !callFollows(tokens[last], rest, addressed):
			continue
		}
		return Match{Phrase: p.text, Rest: strings.Join(rest, " ")}, true
	}
	return Match{}, false
}

// IsName reports whether word is how Deepgram writes the first word of a wake
// phrase: as configured, or as a sound-alike spelling.
func (d *Detector) IsName(word string) bool {
	n := normalise(word)
	if n == "" {
		return false
	}
	for _, p := range d.phrases {
		if n == p.words[0] || soundsLikeWord(n, p.words[0]) {
			return true
		}
	}
	return false
}

func soundsLikeWord(got, want string) bool {
	for _, s := range soundsLike[want] {
		if got == s {
			return true
		}
	}
	return false
}

// callFollows reports whether a sound-alike spelling ending in last reads as
// a call: a comma after it, nothing after it, a call word next, or, after an
// opener that addresses someone (addressed), the name closing its sentence
// ("Hey, Whisper. Summarize …").
func callFollows(last string, rest []string, addressed bool) bool {
	if strings.HasSuffix(last, ",") || len(rest) == 0 || addressed && endsSentence(last) {
		return true
	}
	return callWords[normalise(rest[0])]
}

// Keyterms returns the keyterms for Deepgram's live options: the wake
// phrases first, then issue keys, each once, within Deepgram's limits, as
// before; each wake phrase's keyterm-like word (keytermsLike) goes right
// after it when the list has room left, so it never displaces one of them.
func Keyterms(phrases, issueKeys []string) []string {
	out := make([]string, 0, len(phrases)+len(issueKeys)+len(keytermsLike))
	seen := make(map[string]bool, cap(out))
	tokens := 0
	for _, list := range [][]string{phrases, issueKeys} {
		for _, k := range list {
			k = strings.Join(strings.Fields(k), " ")
			n := len(strings.Fields(k))
			if k == "" || seen[k] || len(out) == MaxKeyterms || tokens+n > MaxKeytermTokens {
				continue
			}
			seen[k] = true
			tokens += n
			out = append(out, k)
		}
	}
	// Each wake phrase's keyterm-like word goes right after it, in the room
	// the list has left: it never displaces a phrase or a key.
	for i := 0; i < len(out); i++ {
		like, ok := keytermsLike[normalise(out[i])]
		if !ok || seen[like] || len(out) == MaxKeyterms || tokens+len(strings.Fields(like)) > MaxKeytermTokens {
			continue
		}
		seen[like] = true
		tokens += len(strings.Fields(like))
		out = slices.Insert(out, i+1, like)
		i++
	}
	return out
}

// LiveKeyterms are the keyterms of the live Deepgram stream (R4): the wake
// phrases, then Dispatch's project keys, within Deepgram's limits
// (Keyterms). Each dial reads List, so a project key that arrives later
// reaches the stream at its next dial.
type LiveKeyterms struct {
	phrases  []string
	projects func() []string
}

// NewLiveKeyterms returns the live stream's keyterms for the wake phrases;
// projects, nil for none, gives Dispatch's project keys at each read.
func NewLiveKeyterms(phrases []string, projects func() []string) *LiveKeyterms {
	return &LiveKeyterms{phrases: slices.Clone(phrases), projects: projects}
}

// List is the keyterms a dial sends now.
func (k *LiveKeyterms) List() []string {
	var keys []string
	if k.projects != nil {
		keys = k.projects()
	}
	return Keyterms(k.phrases, keys)
}

// normalise lowercases w and strips the punctuation around it, keeping an
// inner apostrophe ("what's").
func normalise(w string) string {
	return strings.ToLower(strings.TrimFunc(w, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}))
}

func endsSentence(w string) bool {
	w = strings.TrimRight(w, `"')`)
	return strings.HasSuffix(w, ".") || strings.HasSuffix(w, "?") || strings.HasSuffix(w, "!")
}
