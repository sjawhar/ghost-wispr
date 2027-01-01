package phone

import (
	"regexp"
	"slices"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The undo grammar (round 11 of sjawhar/ghost-wispr #361, lane Words,
// INFRA-10431; Sol's tenth review, finding 7): the voice's undo call takes
// back one write only when Sami's whole undo request, as norm gives it,
// is a small fixed grammar: fillers from a closed list, one undo verb, then
// "it", "that", "this", "that one", a word for his newest write ("the last
// one", "that comment"), or a name that matches exactly one write, then
// "please" at most. Any other request (a second clause, a negation, a
// contrast, a name that matches two writes, any word outside the grammar)
// names no single write: every write of the call not sent yet is stopped,
// and no sent write is taken back (Functions.stopUnsureLocked). The program
// does not try to read free words for which write they exclude: each
// reading it tried left another phrasing that took back a write he had
// set aside.

// undoRead is what Sami's undo request asks for (readUndo).
type undoRead int

const (
	// undoNoAsk is words with no undo verb: they ask to take nothing back.
	undoNoAsk undoRead = iota
	// undoPlain is the grammar with no name: his newest write.
	undoPlain
	// undoNamed is the grammar with a name: the one write it matches.
	undoNamed
	// undoUnsure is every other request: which write is not known.
	undoUnsure
)

// undoFillers are the words an undo request may begin with.
var undoFillers = map[string]bool{"please": true, "okay": true, "ok": true, "oh": true, "um": true, "uh": true, "actually": true,
	"wait": true, "sorry": true}

// undoGrammarVerbs are the undo verbs of the grammar, as norm gives them.
// "take" also takes its object before "back": "take that back".
var undoGrammarVerbs = [][]string{{"take", "back"}, {"do", "not", "send"}, {"dont", "send"}, {"undo"}, {"cancel"}, {"stop"}}

// undoPronouns are the objects that name no write but the newest.
var undoPronouns = map[string]bool{"it": true, "that": true, "this": true, "that one": true, "this one": true}

// undoNewest are the words that, before a noun, say the newest write: "the
// last one", "my latest answer".
var undoNewest = map[string]bool{"last": true, "latest": true, "newest": true}

// undoNouns are the nouns that name a write of any kind.
var undoNouns = map[string]bool{"one": true, "write": true, "thing": true}

// undoNameGlue are the words of a name that name nothing themselves: "the
// comment on the billing exporter rollout", "the comment that says hold
// staging".
var undoNameGlue = map[string]bool{"the": true, "my": true, "on": true, "for": true, "to": true, "of": true, "about": true, "in": true,
	"one": true, "that": true, "which": true, "says": true, "saying": true}

// undoKinds are the kinds of write that word names in an undo request
// (undoKindWords): a message is to an agent, so "agent" names one too.
func undoKinds(word string) []string {
	switch word {
	case "agent", "agents":
		return undoKindWords["message"]
	}
	return undoKindWords[word]
}

// undoSentence is one sentence of Sami's words, with its end marks.
var undoSentence = regexp.MustCompile(`[^.!?]+[.!?]*`)

// undoRequestOf is heard from its first sentence that is not a plain yes
// or a plain no alone: "Yes. Undo the last one." asks "Undo the last one."
// Sami's words since the voice last spoke can hold his answer to a prompt
// of the program's, or to a question of the voice's, before the request;
// such an answer names no write and sets none aside. Every sentence from
// the first other one on is the request.
func undoRequestOf(heard string) string {
	rest := ""
	for _, m := range undoSentence.FindAllStringIndex(heard, -1) {
		s := heard[m[0]:m[1]]
		if !plainYes(s, nil) && !plainNos[strings.Join(strings.Fields(norm(s)), " ")] {
			return heard[m[0]:]
		}
		rest = heard[m[1]:]
	}
	return rest
}

// readUndo reads heard, Sami's words since the voice last spoke, as an undo
// request (the undo grammar), from its first sentence that is no plain
// answer (undoRequestOf). It returns what they ask for, and the words that
// tell the write: for undoPlain, the words that name its kind, if any
// ("that comment"); for undoNamed, the name's words that are not glue
// (undoNameGlue), which must all fit the one write it takes back
// (undoNameFits). A plain spoken undo (plainUndo) is undoPlain.
func readUndo(heard string) (undoRead, []string) {
	heard = undoRequestOf(heard)
	t := norm(heard)
	toks := strings.Fields(t)
	asked := undoVerb.MatchString(t) || slices.Contains(toks, "stop") || slices.Contains(toks, "take") && slices.Contains(toks, "back")
	if !asked {
		return undoNoAsk, nil
	}
	if plainUndo(heard) {
		return undoPlain, nil
	}
	if strings.Contains(heard, "?") {
		return undoUnsure, nil
	}
	for len(toks) > 0 && undoFillers[toks[0]] {
		toks = toks[1:]
	}
	if n := len(toks); n > 0 && toks[n-1] == "please" {
		toks = toks[:n-1]
	}
	var obj []string
	found := false
	for _, v := range undoGrammarVerbs {
		if len(toks) > len(v) && slices.Equal(toks[:len(v)], v) {
			obj, found = toks[len(v):], true
			break
		}
	}
	// "take that back", "take the billing one back"
	if n := len(toks); !found && n > 2 && toks[0] == "take" && toks[n-1] == "back" {
		obj, found = toks[1:n-1], true
	}
	if !found {
		return undoUnsure, nil
	}
	if undoPronouns[strings.Join(obj, " ")] {
		return undoPlain, nil
	}
	if kinds, ok := undoNewestRef(obj); ok {
		return undoPlain, kinds
	}
	if len(obj) > 0 && (obj[0] == "the" || obj[0] == "my") {
		obj = obj[1:]
	}
	var name []string
	for _, w := range obj {
		if !undoNameGlue[w] {
			name = append(name, w)
		}
	}
	if len(name) == 0 {
		return undoUnsure, nil
	}
	return undoNamed, name
}

// undoNewestRef reports whether obj, the object of an undo verb, speaks of
// the newest write and names no other: "that comment", "this one", "the
// last one", "my latest answer", "the last". It returns the words that
// name its kind, if any.
func undoNewestRef(obj []string) ([]string, bool) {
	noun := func(w string) bool { return undoNouns[w] || len(undoKinds(w)) > 0 }
	kind := func(w string) []string {
		if len(undoKinds(w)) > 0 {
			return []string{w}
		}
		return nil
	}
	if len(obj) == 2 && (obj[0] == "that" || obj[0] == "this") && noun(obj[1]) {
		return kind(obj[1]), true
	}
	if len(obj) > 0 && (obj[0] == "the" || obj[0] == "my") {
		obj = obj[1:]
	}
	switch {
	case len(obj) == 1 && undoNewest[obj[0]]:
		return nil, true
	case len(obj) == 2 && undoNewest[obj[0]] && noun(obj[1]):
		return kind(obj[1]), true
	}
	return nil, false
}

// undoKindFits reports whether each of words, the words of an undo request
// that name a kind (readUndo), names kind.
func undoKindFits(words []string, kind string) bool {
	for _, w := range words {
		if !slices.Contains(undoKinds(w), kind) {
			return false
		}
	}
	return true
}

// undoNameFits reports whether each word of name is a word of write a's
// own (the stems of its title, issue, summary, text and agent's title) or
// names its kind (undoKinds).
func undoNameFits(name []string, a *act) bool {
	stems := nameStems(spokenTitle(a.Title) + " " + a.Issue + " " + a.Summary + " " + a.Text + " " + a.agent)
	for _, w := range name {
		if !stems[stem(w)] && !slices.Contains(undoKinds(w), a.Kind) {
			return false
		}
	}
	return true
}

// namedLocked is the one write that name fits (undoNameFits): the one of
// the writes that can still be taken back (undoableLocked), or, when it
// fits none of those, the one of all writes, which is then told why it
// cannot be taken back. It is nil when the name fits none, or more than
// one. f.mu is held.
func (f *Functions) namedLocked(name []string) *act {
	var live, all []*act
	for _, a := range f.acts {
		if !undoNameFits(name, a) {
			continue
		}
		all = append(all, a)
		if f.undoableLocked(a) {
			live = append(live, a)
		}
	}
	switch {
	case len(live) == 1:
		return live[0]
	case len(live) == 0 && len(all) == 1:
		return all[0]
	}
	return nil
}

// newestLiveLocked is the newest write that can still be taken back
// (undoableLocked), or w when it is newer; nil for none. f.mu is held.
func (f *Functions) newestLiveLocked(w *act) *act {
	for i := len(f.acts) - 1; i >= 0; i-- {
		if a := f.acts[i]; a == w || f.undoableLocked(a) {
			return a
		}
	}
	return nil
}

// undoUnsureWhy is why an undo request stops every write not sent yet.
const undoUnsureWhy = "Sami's words do not name one write exactly"

// stopUnsureLocked answers an undo call whose words, heard, name no single
// write (readUndo, namedLocked): every write of conversation conv not sent
// yet is stopped, its proposal waiting dropped and each write in its undo
// time cancelled, each with its undone note, so Sami hears "Not sent." for
// each; no write sent, or being sent, is taken back. The writes in their
// undo time are cancelled in one step of the queue (Queue.stopAll), so no
// due timer sends one of them once the stop began (Sol's eleventh review,
// finding 7: they were cancelled one at a time, and a timer that fired
// between two cancels sent the second). The result tells the voice which
// writes were stopped, so that it can propose again any he still wants.
// f.mu is held, and is released.
func (f *Functions) stopUnsureLocked(conv string, call *tools.Call) tools.Result {
	type stop struct {
		w *act
		n *Note
	}
	var stopped []stop
	var queued []*act
	for _, w := range f.acts {
		if w.Conv != conv {
			continue
		}
		switch f.stateLocked(w) {
		case StateProposed:
			stopped = append(stopped, stop{w, f.dropLocked(w, undoUnsureWhy, true)})
		case StateQueued:
			queued = append(queued, w)
		}
	}
	ids := make([]string, len(queued))
	for i, w := range queued {
		ids[i] = w.ID
	}
	cancelled := f.queue.stopAll(ids)
	for i := range cancelled {
		p := &cancelled[i]
		stopped = append(stopped, stop{queued[slices.Index(ids, p.Act)], undoneNote(p, undoUnsureWhy)})
	}
	slices.SortStableFunc(stopped, func(a, b stop) int { return slices.Index(f.acts, a.w) - slices.Index(f.acts, b.w) })
	f.mu.Unlock()
	heard := quoted(cut(call.Heard, 200))
	if len(stopped) == 0 {
		f.cfg.Audit.Write(call.ID, "undo_refused", map[string]any{"by": "undo", "heard": call.Heard, "why": undoUnsureWhy})
		return undoLine(tools.StatusRefused, "", "Nothing was taken back: "+undoUnsureWhy+" ("+heard+"), and no write of this call waits for a yes or in its undo time. Ask him which write he means.")
	}
	names := make([]string, len(stopped))
	for i, s := range stopped {
		w := s.w
		names[i] = "the " + w.Summary + " on " + w.Title
		f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "title": w.Title, "by": "undo_unsure",
			"heard": call.Heard})
		if s.n != nil {
			f.note(s.n)
		}
	}
	return undoLine(tools.StatusOK, stopped[len(stopped)-1].w.ID, undoUnsureWhy+" ("+heard+"), so every write of this call not sent yet was stopped, and none of them was sent: "+
		strings.Join(names, "; ")+". Tell Sami which writes were stopped, and propose again any he still wants sent.")
}
