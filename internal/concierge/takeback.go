package concierge

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The room's take-backs ("what about ABC-42? never mind, what about
// ABC-12?") and its questions, as the Supervisor reads them: a take-back
// withdraws the words said before it from the turn and from the room's
// recent words, so neither the Concierge's model nor any read of the record
// gets them (voice.SupervisorConfig.TakeBack); a question ends the hold
// after a misheard name (voice.SupervisorConfig.Asks). Neither decides what
// the Concierge does with a turn: its model does (R5).

// replyText is what reply, the room's finals one a line, says after its
// last take-back (afterTakeBack), found on the finals as Deepgram wrote
// them; then joined as a turn is, and its keys written over the whole
// (writeKeys), so a key split across finals ("ABC forty" / "two") is one key
// (Main, after Sol's seventh review of #191). Nothing said before the
// take-back is in it.
func (v projectsView) replyText(reply string) string {
	return v.writeKeys(strings.Join(strings.Fields(afterTakeBack(reply)), " "))
}

// writeKeys writes the keys of the view's projects said in a spoken form
// ("ABC forty two") as keys, as the Supervisor writes a turn's
// (transcript.WriteKeys). With no project known it writes none.
func (v projectsView) writeKeys(text string) string {
	if text == "" || len(v.known) == 0 {
		return text
	}
	projects := make([]string, 0, len(v.known))
	for project := range v.known {
		projects = append(projects, project)
	}
	return transcript.WriteKeys(text, projects)
}

// takeBacks are the clauses that take back what was said before them, as
// "Wispr, never mind" does, after the words that may open a clause.
var takeBacks = set([]string{"stop", "never mind", "nevermind", "cancel", "forget it", "enough", "that's all", "thats all"})

// afterTakeBack is what reply says after its last take-back: a clause (cut
// at a stop, a comma or a line; each final of the room's reply is a line,
// voice.Exchange.Reply) that, after the words that may open one
// (clauseOpeners, replyFillers, a no: "okay", "actually", "no", "uh", "so",
// "well"), is exactly a take-back phrase (takeBacks) and nothing else, and
// ends in no question mark. A take-back cancels what was said before it:
// "what about ABC-12? okay, never mind" says nothing after it, and answers
// nothing, as "Wispr, never mind" answers nothing; "never mind. what about
// ABC-12?" says the question. A clause with any other word, a question word
// or a question mark is no take-back: "stop the rollout?", "never mind the
// budget what about ABC-12?" (Sol's sixth review of #191, where a prefix
// match took them for take-backs). Nor is a clause inside a quotation: a
// quoted word or passage is what the room is talking about, `did ABC-12,
// "Cancel", ship?` and `does ABC-12 show "Please, cancel, then retry"?`
// (Sol's tenth and eleventh reviews of #191). Quotations are found over the
// whole reply first (quotedSpans), across commas and finals, and a
// take-back is a clause wholly outside them that holds no quote mark. With
// no take-back, it is reply.
func afterTakeBack(reply string) string {
	quoted := quotedSpans(reply)
	rest := reply
	for start := 0; start < len(reply); {
		end, next := len(reply), len(reply)
		if i := strings.IndexAny(reply[start:], ",;:.!?\n"); i >= 0 {
			end, next = start+i, start+i+1
		}
		clause := reply[start:end]
		if (end == len(reply) || reply[end] != '?') && !inSpans(quoted, start, end) && !transcript.Quoted(clause) && takesBack(clause) {
			rest = reply[next:]
		}
		start = next
	}
	return strings.TrimSpace(rest)
}

// takesItBack reports whether reply, the room's finals one a line, holds a
// take-back (afterTakeBack). Found on the raw finals, a take-back that the
// end of a final ends is a clause of its own; in a turn the Supervisor joined
// with spaces it is not ("what about ABC-42? never mind what about ABC-12?"),
// so the answer reads the raw cut (replyText), never the joined turn (Sol's
// eighth review of #191).
func takesItBack(reply string) bool {
	return afterTakeBack(reply) != strings.TrimSpace(reply)
}

// TakeBack is the room's last take-back in finals, one a line, keys
// unwritten, as the answer finds it (afterTakeBack): taken reports one, and
// rest is what the finals say after it. The Supervisor drops what it
// cancelled from the room's recent words (voice.Config.TakeBack).
func TakeBack(finals string) (rest string, taken bool) {
	rest = afterTakeBack(finals)
	return rest, rest != strings.TrimSpace(finals)
}

// inWord reports whether r is a letter or a digit.
func inWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// afterBreak reports whether text[:i] ends where a quotation opens rather
// than closes: at text's start, after a space or a line (a final's end), or
// after an opening bracket or mark. What follows the mark does not count: a
// final can end with its opener (Sol's thirteenth review of #191).
func afterBreak(text string, i int) bool {
	if i == 0 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(text[:i])
	return unicode.IsSpace(prev) || unicode.In(prev, unicode.Ps, unicode.Pi)
}

// quoteKind is the kind of quotation a mark belongs to, which only a mark of
// the same kind closes, and whether the mark may open and close one.
type quoteKind struct {
	kind        string
	open, close bool
}

// quoteKinds are the kinds of the marks people pair. A double mark closes
// any double quotation (“…”, „…“, “…" as speech-to-text mixes them), a single
// mark any single one, a guillemet any guillemet quotation (« », and » « as
// some languages write them); corner brackets pair only as opener and
// closer. Any other quotation mark (transcript.QuoteMark) is its own kind, which only
// the same mark closes: an initial mark (Pi) opens, a final one (Pf)
// closes, and one that is neither does both (Sol's thirteenth review of
// #191: ⸂ and ⸅ are no pair).
var quoteKinds = map[rune]quoteKind{
	'"': {"double", true, true}, '＂': {"double", true, true},
	'“': {"double", true, true}, '”': {"double", true, true},
	'„': {"double", true, false}, '‟': {"double", true, false},
	'〝': {"double", true, false}, '〞': {"double", false, true}, '〟': {"double", false, true},
	'\'': {"single", true, true}, '＇': {"single", true, true},
	'‘': {"single", true, true}, '’': {"single", true, true},
	'‚': {"single", true, false}, '‛': {"single", true, false},
	'«': {"guillemet", true, true}, '»': {"guillemet", true, true},
	'‹': {"single guillemet", true, true}, '›': {"single guillemet", true, true},
	'「': {"corner", true, false}, '」': {"corner", false, true},
	'『': {"white corner", true, false}, '』': {"white corner", false, true},
	'﹁': {"vertical corner", true, false}, '﹂': {"vertical corner", false, true},
	'﹃': {"vertical white corner", true, false}, '﹄': {"vertical white corner", false, true},
}

// kindOf is the quotation kind of r, a quotation mark (transcript.QuoteMark).
func kindOf(r rune) quoteKind {
	if k, ok := quoteKinds[r]; ok {
		return k
	}
	switch {
	case unicode.Is(unicode.Pi, r):
		return quoteKind{string(r), true, false}
	case unicode.Is(unicode.Pf, r):
		return quoteKind{string(r), false, true}
	}
	return quoteKind{string(r), true, true}
}

// quotedSpans are text's quotations, as byte ranges from the opening mark
// through the closing one, across commas, stops and lines (Main, after Sol's
// twelfth and thirteenth reviews of #191):
//   - A mark closes the innermost open quotation of its own kind
//     (quoteKinds) and every quotation opened inside it, so quotations
//     nest: "Press 'Retry' now".
//   - A mark that both opens and closes (", ', ” and the like) is told by
//     what comes before it, never after: after text's start, a space or a
//     line it opens (`does ABC-12 show "` as a final's end), after a word
//     it closes. An initial mark (“, «, ‹, 「…) opens whatever surrounds it,
//     unless it closes a quotation of its kind after a word (German „…“).
//   - A single mark after a letter or a digit is an apostrophe ("the
//     users' option"), never an opener or a closer, unless it closes an
//     open single quotation; a mark inside a word ("don’t") is one too.
//   - A quotation never closed is no quotation: its opener is a mark like
//     any other, and a take-back after it still takes back (`does ABC-42
//     show "Retry?` then "never mind").
func quotedSpans(text string) [][2]int {
	var spans [][2]int
	var open []quoteOpener
	for i, r := range text {
		if !transcript.QuoteMark(r) {
			continue
		}
		size := utf8.RuneLen(r)
		if !transcript.QuoteAt(text, i, size) {
			continue
		}
		k := kindOf(r)
		opener := afterBreak(text, i)
		if at := innermost(open, k.kind); k.close && at >= 0 && (!k.open || !opener) {
			spans = append(spans, [2]int{open[at].at, i + size})
			open = open[:at]
			continue
		}
		prev, _ := utf8.DecodeLastRuneInString(text[:i])
		if k.kind == "single" && inWord(prev) {
			continue // an apostrophe after a word
		}
		if k.open && (!k.close || opener || unicode.Is(unicode.Pi, r)) {
			open = append(open, quoteOpener{k.kind, i})
		}
	}
	return spans
}

// quoteOpener is a quotation's opening mark: its kind and where it is.
type quoteOpener struct {
	kind string
	at   int
}

// innermost is the index of the last opener of kind in open, -1 for none.
func innermost(open []quoteOpener, kind string) int {
	for j := len(open) - 1; j >= 0; j-- {
		if open[j].kind == kind {
			return j
		}
	}
	return -1
}

// inSpans reports whether text[start:end] overlaps any of spans.
func inSpans(spans [][2]int, start, end int) bool {
	for _, span := range spans {
		if start < span[1] && span[0] < end {
			return true
		}
	}
	return false
}

// roomFinals is the room's raw words that a take-back is found on: the reply
// to Wispr's question (voice.Exchange.Reply), else the current turn's own
// finals (voice.Exchange.Finals), one a line, else turn. The current turn's
// finals decide even when a vendor words its question otherwise (Sol's
// eleventh review of #191); the Supervisor clears them once it hands the
// turn to an answer, so a vendor's next question is never cut by the turn
// before (Sol's tenth review).
func roomFinals(x *voice.Exchange, turn string) string {
	for _, finals := range []string{x.Reply, x.Finals} {
		if strings.TrimSpace(finals) != "" {
			return finals
		}
	}
	return turn
}

// takesBack reports whether clause, with no question mark, is a take-back
// phrase after the words that may open a clause (afterTakeBack).
func takesBack(clause string) bool {
	words := lowerWords(clause)
	for len(words) > 0 && (clauseOpeners[words[0]] || replyFillers[words[0]] || noWords[words[0]]) {
		words = words[1:]
	}
	return len(words) > 0 && takeBacks[strings.Join(words, " ")]
}

var (
	// replyFillers may begin a clause: "uh, never mind".
	replyFillers = set(strings.Fields("uh um oh well hmm mm"))
	// noWords may begin a take-back: "no, never mind".
	noWords = set(strings.Fields("no nope nah"))
	// clauseOpeners may come before the word that starts a clause: "okay,
	// what about the budget", "and when does it land".
	clauseOpeners = set(strings.Fields("uh um oh well hmm mm okay ok so and but then also right yeah yes actually"))
	// questionWords start a question, and auxiliaries are the verbs a
	// direct question puts before its subject.
	questionWords = set(strings.Fields("when where why how what which who whom whose whether"))
	auxiliaries   = set(strings.Fields("is are was were will would can could should shall may might must has have had does do did"))
)

// lowerWords are text's words, lower case, split at whatever is no letter,
// digit or apostrophe; an apostrophe stays in its word ("that's").
func lowerWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.ReplaceAll(text, "’", "'")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
}

// Asks reports whether turn is a question (asks): the Supervisor's gate for
// the finals after a chime whose final held the name but no call, which wait
// for one that asks (voice.SupervisorConfig.Asks; dispatch://INFRA-4592).
func Asks(turn string) bool { return asks(turn) }

// asks reports whether turn is a question: it holds a question mark, or a
// clause of it starts, after the words that may open one (clauseOpeners),
// with a question word or a verb a question puts first (questionWords,
// auxiliaries, "am"; "what's" is "what", "isn't" is "is"). Inside a clause
// such a word asks nothing: "we can move on", "let's see what it is". An
// issue key is a word of its clause, so "okay, ABC-12 can wait" asks
// nothing.
func asks(turn string) bool {
	if strings.Contains(turn, "?") {
		return true
	}
	for _, clause := range strings.FieldsFunc(turn, func(r rune) bool { return strings.ContainsRune(",;:.!", r) }) {
		for _, word := range lowerWords(clause) {
			if clauseOpeners[word] {
				continue
			}
			base, _, _ := strings.Cut(word, "'")
			switch word {
			case "can't":
				base = "can"
			case "won't":
				base = "will"
			default:
				if verb, ok := strings.CutSuffix(word, "n't"); ok {
					base = verb
				}
			}
			if questionWords[base] || auxiliaries[base] || base == "am" {
				return true
			}
			break
		}
	}
	return false
}
