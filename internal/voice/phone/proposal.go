package phone

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// A write is a proposal first (round 5 of #361, INFRA-10431). answer_ask,
// review, comment, ask_agent, tell_agent, and an undo that deletes a sent
// comment or withdraws a sent message, each make one proposal the server
// holds: its action, its target, the snapshot it was built from, and the
// exact text it sends. The server writes the proposal's sentence, and the
// voice says it word for word. Sami's words never authorize a write by
// what they say about it: in confirm mode only a plain yes after he heard
// the whole proposal commits it, and in at-once mode it leaves when the
// queue's undo time after he heard it ends.

// PostMode is how a proposal Sami heard to its end leaves. The zero value
// is PostConfirm.
type PostMode uint8

const (
	// PostConfirm, the default, sends a proposal only when Sami says a
	// plain yes after he heard it to its end, at once: the yes is his
	// consent.
	PostConfirm PostMode = iota
	// PostAtOnce sends a proposal when the queue's undo time after Sami
	// heard it to its end ends, unless he says undo, with no yes
	// (INFRA-3416 v33). Its known risk: words inside an ask can steer the
	// voice to a write, which then leaves unless Sami stops it.
	PostAtOnce
)

// String is the mode as POST_MODE names it.
func (m PostMode) String() string {
	if m == PostAtOnce {
		return "at-once"
	}
	return "confirm"
}

// ParsePostMode reads POST_MODE: unset or "confirm" is PostConfirm,
// "at-once" is PostAtOnce, and any other value is an error.
func ParsePostMode(s string) (PostMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", PostConfirm.String():
		return PostConfirm, nil
	case PostAtOnce.String():
		return PostAtOnce, nil
	}
	return PostConfirm, fmt.Errorf("POST_MODE is %q: it must be unset, confirm or at-once", s)
}

// The states of a write before it reaches the queue (Functions.ActState):
// proposed, waiting to be heard or answered; dropped, never sent; and
// committed, handed to the queue, whose states follow.
const (
	StateProposed  = "proposed"
	StateDropped   = "dropped"
	stateCommitted = "committed"
)

// The kinds of the writes an undo proposes.
const (
	kindDelete   = "delete_comment"
	kindWithdraw = "withdraw_message"
)

// withdrawText is what a withdrawal tells the agent.
const withdrawText = "Please ignore my last message: I took it back."

// maxFreeText bounds the free text of a proposal, which Sami hears word for
// word.
const maxFreeText = 600

// maxActs bounds the writes kept (Functions.acts).
const maxActs = 200

// A review's verdict (act.Verdict, Pending.Verdict).
const (
	verdictApprove = "approve"
	verdictChanges = "request_changes"
)

// act is one write, from its proposal to its outcome.
type act struct {
	ID   string // w1, w2, … in the order proposed; the queue item has the same
	Kind string // the function that proposed it, or kindDelete, kindWithdraw
	// Verdict is a review's: verdictApprove or verdictChanges; "" for
	// every other write.
	Verdict string
	// Conv and Call are the conversation and the function call that
	// proposed it.
	Conv, Call string
	// AskID is the ask an answer, a review or a decline is on; asks are
	// the asks the write is on, for the claim check: for a comment those on
	// its issue, for a message those its session wrote.
	AskID string
	asks  []string
	// Title is the target's issue title, Summary what the write is, in
	// words (the page and the notes show them).
	Title, Summary string
	// Sentence is what the voice says word for word; words are its words
	// (normWords), which Sami must hear in order; verbs are the action
	// words a plain yes may hold besides its affirmatives.
	Sentence string
	words    []string
	verbs    [][]string
	// At is when it was proposed, HeardAt when Sami heard its sentence to
	// its end.
	At, HeardAt time.Time
	// State is StateProposed, StateDropped (with Why) or stateCommitted.
	State, Why string
	send       func(context.Context) error
	// Issue and Session are a comment's issue and a message's session;
	// Text is the free text it sends, without its signature.
	Issue, Session, Text string
	// Made is the comment's or the message's id, once sent; Delivery is
	// what the relay settled of a message; TakenBack is set once a
	// deletion or a withdrawal of it was sent.
	Made, Delivery string
	TakenBack      bool
	// Target is the act a deletion or a withdrawal takes back.
	Target string
}

// view is w as the queue's Pending, in state.
func (w *act) view(state string) Pending {
	return Pending{Act: w.ID, Kind: w.Kind, Verdict: w.Verdict, AskID: w.AskID, Title: w.Title, Summary: w.Summary, Call: w.Call, At: w.At, State: state}
}

// turn is w as a write of Sami's turn, for the claim check.
func (w *act) turn() turnAct {
	return turnAct{act: w.ID, kind: w.Kind, verdict: w.Verdict, ask: w.AskID, asks: slices.Clone(w.asks)}
}

// signature ends every write: it claims no words of Sami's, only how the
// write was consented to.
func (f *Functions) signature() string {
	if f.mode == PostAtOnce {
		return "(Sami, by voice, not confirmed)"
	}
	return "(Sami, confirmed by voice)"
}

// signed is text as it is written to Dispatch: the text the proposal says,
// then its signature.
func (f *Functions) signed(text string) string {
	if text == "" {
		return f.signature()
	}
	return text + "\n\n" + f.signature()
}

// freeText is the free text of a proposal, its spaces collapsed: what the
// voice says and what is written are this, word for word.
func freeText(s string) (string, error) {
	t := strings.Join(strings.Fields(s), " ")
	if n := utf8.RuneCountInString(t); n > maxFreeText {
		return "", fmt.Errorf("the text is %d characters, and a proposal holds at most %d: Sami hears it word for word. Ask him for a shorter text", n, maxFreeText)
	}
	return t, nil
}

var (
	ones = []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve",
		"thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen"}
	tens = []string{"", "", "twenty", "thirty", "forty", "fifty", "sixty", "seventy", "eighty", "ninety"}
)

// spokenNumber is n in words, up to a million; digits past it.
func spokenNumber(n int) string {
	switch {
	case n < 0 || n >= 1_000_000:
		return strconv.Itoa(n)
	case n < 20:
		return ones[n]
	case n < 100:
		if n%10 == 0 {
			return tens[n/10]
		}
		return tens[n/10] + " " + ones[n%10]
	case n < 1000:
		s := ones[n/100] + " hundred"
		if n%100 != 0 {
			s += " " + spokenNumber(n%100)
		}
		return s
	}
	s := spokenNumber(n/1000) + " thousand"
	if n%1000 != 0 {
		s += " " + spokenNumber(n%1000)
	}
	return s
}

var digitRun = regexp.MustCompile(`\b[0-9]+\b`)

// spokenDigits is s with each number on its own in words.
func spokenDigits(s string) string {
	return digitRun.ReplaceAllStringFunc(s, func(d string) string {
		n, err := strconv.Atoi(d)
		if err != nil {
			return d
		}
		return spokenNumber(n)
	})
}

// titleKey is an issue's key in a title ("ABC-12"): an id the voice never
// says.
var titleKey = regexp.MustCompile(`\b[A-Z][A-Z0-9]*-[0-9]+\b`)

// emptyBrackets are what a title keeps of "(ABC-12)" without its key.
var emptyBrackets = regexp.MustCompile(`\(\s*\)|\[\s*\]`)

// speakable is s without the ids it holds (an issue key, Plain's "(an
// id)"), the brackets they leave, and end marks.
func speakable(s string) string {
	s = strings.ReplaceAll(titleKey.ReplaceAllString(s, ""), "(an id)", "")
	s = strings.Join(strings.Fields(emptyBrackets.ReplaceAllString(s, "")), " ")
	return strings.Trim(s, " .?!:;,-")
}

// spokenTitle is an issue title as a proposal says it.
func spokenTitle(title string) string {
	if t := spokenDigits(speakable(Plain(title))); t != "" {
		return t
	}
	return "this ask"
}

var docExtension = regexp.MustCompile(`\.[A-Za-z0-9]{1,5}$`)

// spokenDoc is a document's name as a proposal says it: no extension, and
// words for its dashes, underscores and numbers ("release-notes.md" is
// "release notes").
func spokenDoc(name string) string {
	n := docExtension.ReplaceAllString(strings.TrimSpace(name), "")
	n = strings.NewReplacer("-", " ", "_", " ", "/", " ", ".", " ").Replace(n)
	return spokenDigits(strings.Join(strings.Fields(n), " "))
}

// quoted is free text as a proposal holds it.
func quoted(text string) string { return `"` + text + `"` }

// endSentence ends s with a full stop unless it ends with one already, or
// with a quote that does.
func endSentence(s string) string {
	t := strings.TrimSuffix(s, `"`)
	if strings.HasSuffix(t, ".") || strings.HasSuffix(t, "!") || strings.HasSuffix(t, "?") {
		return s
	}
	return s + "."
}

// spokenList joins items as speech does: "a", "a and b", "a, b, and c".
func spokenList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// phrases are verbs as plainYes takes them: each a phrase of words.
func phrases(verbs ...string) [][]string {
	out := make([][]string, len(verbs))
	for i, v := range verbs {
		out[i] = strings.Fields(v)
	}
	return out
}

// wordAt is one word of a text (norm's words), and where it is in that
// text, in bytes.
type wordAt struct {
	text       string
	start, end int
}

// normWords are text's words as norm makes them (lower case, apostrophes
// dropped, every other mark a break), each with where it is in text: a
// word maps to the fragment of a speech that holds it.
func normWords(text string) []wordAt {
	var out []wordAt
	var b strings.Builder
	start := -1
	flush := func(end int) {
		if start >= 0 {
			out = append(out, wordAt{text: b.String(), start: start, end: end})
			b.Reset()
			start = -1
		}
	}
	for i, r := range text {
		if r == '\'' || r == '’' {
			continue
		}
		if l := unicode.ToLower(r); l >= 'a' && l <= 'z' || l >= '0' && l <= '9' {
			if start < 0 {
				start = i
			}
			b.WriteRune(l)
			continue
		}
		flush(i)
	}
	flush(len(text))
	return out
}

// wordsOf are text's words (normWords), without where they are.
func wordsOf(text string) []string {
	ws := normWords(text)
	out := make([]string, len(ws))
	for i := range ws {
		out[i] = ws[i].text
	}
	return out
}

// affirmatives are the words of a plain yes.
var affirmatives = phrases("yes", "yeah", "yep", "sure", "okay", "ok", "please", "go ahead", "do it", "send it", "correct", "thats right")

// yesObjects may follow a proposal's verb in a plain yes: "approve it".
var yesObjects = map[string]bool{"it": true, "that": true, "this": true, "them": true}

// leading is how many of toks the first of ps that begins them holds, or 0.
func leading(toks []string, ps [][]string) int {
	for _, p := range ps {
		if len(p) > 0 && len(toks) >= len(p) && slices.Equal(toks[:len(p)], p) {
			return len(p)
		}
	}
	return 0
}

// allPlayed reports whether every word of text is one the voice played in
// the echo window (played, as the echo check reads it): such a transcript
// can be the voice's own words come back through the microphone, and a
// one-word "yes", which the echo check (two words or more) cannot judge,
// must never answer a proposal.
func allPlayed(text, played string) bool {
	words := strings.Fields(norm(text))
	if len(words) == 0 {
		return false
	}
	said := strings.Fields(norm(played))
	for _, w := range words {
		if !slices.Contains(said, w) {
			return false
		}
	}
	return true
}

// plainYes reports whether text is a plain yes to a proposal whose action
// words are verbs: affirmatives ("yes", "go ahead", "send it"), and maybe
// the proposal's own verb ("yes, approve it"), and nothing else. A
// question, a negation, a change or a word that names anything is not one:
// at least one affirmative is needed, and every word must be one of them.
func plainYes(text string, verbs [][]string) bool {
	if strings.Contains(text, "?") {
		return false
	}
	toks := strings.Fields(norm(text))
	yes := false
	for len(toks) > 0 {
		if n := leading(toks, affirmatives); n > 0 {
			yes, toks = true, toks[n:]
			continue
		}
		n := leading(toks, verbs)
		if n == 0 {
			return false
		}
		toks = toks[n:]
		if len(toks) > 0 && yesObjects[toks[0]] {
			toks = toks[1:]
		}
	}
	return yes
}

// ending is what a proposal of kind asks Sami to do. In confirm mode it
// asks a question that holds no word a plain yes is made of (affirmatives,
// a proposal's verbs): the proposal's own last words, echoed back from the
// speaker, can never be taken for Sami's yes (allPlayed).
func (f *Functions) ending(kind string) string {
	if f.mode == PostAtOnce {
		secs := max(1, int(f.queue.Wait().Round(time.Second)/time.Second))
		unit := " seconds"
		if secs == 1 {
			unit = " second"
		}
		return "Say undo within " + spokenNumber(secs) + unit + " to stop it."
	}
	switch kind {
	case kindDelete:
		return "Do you want it deleted? Anything else drops it."
	case kindWithdraw:
		return "Do you want it withdrawn? Anything else drops it."
	}
	return "Do you want it sent? Anything else drops it."
}

// leaves is how the function descriptions tell the voice a proposal
// leaves.
func (f *Functions) leaves() string {
	say := " Nothing is sent by the call: its result gives the proposal, a sentence you say to Sami word for word, exactly as written, and nothing else in that sentence."
	if f.mode == PostAtOnce {
		return say + " The program sends it " + f.queue.Wait().String() + " after Sami has heard it to its end, unless he says undo; never say it was sent until the program's outcome line says so."
	}
	return say + " The program sends it only when Sami says a plain yes after he heard it to its end; never say it was sent until the program's outcome line says so."
}

// propose makes w the pending proposal of the call that ctx runs: it
// replaces the proposal before it, which is dropped, and gives the voice w's
// sentence to say. A call cancelled, or a voice that is stopping, proposes
// nothing.
func (f *Functions) propose(ctx context.Context, call *tools.Call, w *act) tools.Result {
	ref, _ := ctx.Value(callRefKey{}).(callRef)
	f.mu.Lock()
	if f.closing {
		f.mu.Unlock()
		f.cfg.Audit.Write(call.ID, "refused_shutdown", map[string]any{"function": call.Name})
		return jsonOut(tools.StatusRefused, map[string]string{"error": "The voice is stopping: nothing was proposed or sent.",
			"say": "Tell Sami the voice is stopping and nothing was sent; he can do it in Dispatch."})
	}
	var r *runningCall
	if reg := f.convs[ref.conv]; reg != nil && ref.id != "" {
		r = reg.running[ref.id]
	}
	if ctx.Err() != nil || r != nil && r.cancelled {
		f.mu.Unlock()
		return jsonOut(tools.StatusCancelled, map[string]string{"error": "The call was cancelled: nothing was proposed or sent."})
	}
	f.nActs++
	w.ID = "w" + strconv.Itoa(f.nActs)
	w.Conv, w.Call, w.At, w.State = ref.conv, call.ID, time.Now(), StateProposed
	w.Sentence += " " + f.ending(w.Kind)
	w.words = wordsOf(w.Sentence)
	if r != nil {
		r.act = w.ID
	}
	old := f.proposed
	f.proposed = w
	f.acts = append(f.acts, w)
	if len(f.acts) > maxActs {
		f.acts = slices.Delete(f.acts, 0, len(f.acts)-maxActs)
	}
	var dropped *Note
	if old != nil {
		dropped = f.dropLocked(old, "replaced by "+w.ID+", a newer proposal", false)
	}
	f.mu.Unlock()
	if dropped != nil {
		f.note(dropped)
	}
	waits := "yes"
	if f.mode == PostAtOnce {
		waits = "undo"
	}
	f.cfg.Audit.Write(call.ID, "proposed", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "title": w.Title, "summary": w.Summary,
		"sentence": w.Sentence, "text": w.Text, "mode": f.mode.String()})
	return jsonOut(tools.StatusOK, map[string]string{"act": w.ID, "proposal": w.Sentence, "waits_for": waits,
		"say": "Say this proposal to Sami word for word, exactly as written, as your whole reply. Nothing is sent yet: never say that it was sent, answered or approved until the program's outcome line says so."})
}

// dropLocked ends proposal w unsent, for why. In at-once mode, where no
// yes of Sami's is awaited that would tell him, a drop he did not ask for
// (byHim) gives a failure note for the page and the voice, which the caller
// sends. f.mu is held.
func (f *Functions) dropLocked(w *act, why string, byHim bool) *Note {
	if f.proposed == w {
		f.proposed = nil
	}
	w.State, w.Why = StateDropped, why
	f.cfg.Audit.Write(w.Call, "proposal_dropped", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "why": why})
	if f.mode != PostAtOnce || byHim {
		return nil
	}
	return &Note{Kind: "failed", Act: w.ID, Ask: w.AskID, Title: w.Title, Text: "the proposed " + w.Summary + " was not sent: " + why}
}

// commitLocked hands proposal w to the queue, to leave after wait. f.mu
// is held: no undo sees it between its proposal and the queue.
func (f *Functions) commitLocked(w *act, wait time.Duration, by string) error {
	if _, err := f.queue.Add(w.ID, w.Kind, w.AskID, w.Title, w.Summary, w.Call, wait, w.send); err != nil {
		w.State, w.Why = StateDropped, err.Error()
		f.cfg.Audit.Write(w.Call, "proposal_dropped", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "why": err.Error()})
		return err
	}
	w.State = stateCommitted
	f.cfg.Audit.Write(w.Call, "proposal_committed", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "by": by, "wait_ms": wait.Milliseconds()})
	return nil
}

// heldProposal is the pending proposal as the call matches speech to it.
type heldProposal struct {
	id    string
	words []string
	at    time.Time
	heard bool
}

// proposalOf is the pending proposal of conversation conv, if any.
func (f *Functions) proposalOf(conv string) (heldProposal, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.proposed
	if w == nil || w.Conv != conv {
		return heldProposal{}, false
	}
	return heldProposal{id: w.ID, words: w.words, at: w.At, heard: !w.HeardAt.IsZero()}, true
}

// proposalHeard takes Sami's having heard proposal id of conversation conv
// to its end, at at, once. In at-once mode its undo time starts now.
func (f *Functions) proposalHeard(conv, id string, at time.Time) {
	f.mu.Lock()
	w := f.proposed
	if w == nil || w.ID != id || w.Conv != conv || !w.HeardAt.IsZero() {
		f.mu.Unlock()
		return
	}
	w.HeardAt = at
	f.cfg.Audit.Write(w.Call, "proposal_heard", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID})
	var n *Note
	if f.mode == PostAtOnce {
		f.proposed = nil
		if err := f.commitLocked(w, f.queue.Wait(), "heard, in at-once mode"); err != nil {
			n = &Note{Kind: "failed", Act: w.ID, Ask: w.AskID, Title: w.Title, Text: "the proposed " + w.Summary + " was not sent: " + err.Error()}
		}
	}
	f.mu.Unlock()
	if n != nil {
		f.note(n)
	}
}

// replyTo takes an utterance of Sami's (text, whose transcript came at at,
// judged no echo) as his answer to proposal id of conversation conv, and
// returns what the voice must be told, and the act it committed, if any.
// said is whether the voice has said the proposal's words whole, heard or
// not; voiceDone whether a speech the voice began after the proposal has
// ended. In confirm mode, the first utterance after Sami heard the whole
// proposal decides it: a plain yes commits it, to leave at once, and any
// other words drop it. An utterance while it is not heard yet drops it once
// the voice has had its turn (voiceDone): it was never heard. A yes before
// it was heard is no yes.
func (f *Functions) replyTo(conv, id, text string, at time.Time, said, voiceDone bool) (tell, committed string) {
	f.mu.Lock()
	w := f.proposed
	if w == nil || w.ID != id || w.Conv != conv || !at.After(w.At) {
		f.mu.Unlock()
		return "", ""
	}
	what := w.Summary + " on " + w.Title
	heard := !w.HeardAt.IsZero() && at.After(w.HeardAt)
	confirm := f.mode != PostAtOnce
	switch {
	case confirm && heard && plainYes(text, w.verbs):
		f.proposed = nil
		err := f.commitLocked(w, 0, "Sami's yes: "+text)
		f.mu.Unlock()
		if err != nil {
			return "Program note: Sami said yes, but the voice is stopping, so the " + what + " was not sent. Tell him he can do it in Dispatch.", ""
		}
		return "Program note: Sami said yes, so the program is sending the " + what + " now. Say only that it is being sent; another program note tells when Dispatch has it.", w.ID
	case confirm && heard:
		f.dropLocked(w, "Sami's answer was not a plain yes: "+quoted(cut(text, 200)), true)
		f.mu.Unlock()
		return "Program note: the proposed " + what + " was dropped and nothing was sent: Sami's answer was not a plain yes. Act on what he said; any write needs a new proposal.", ""
	case confirm && said && plainYes(text, w.verbs):
		f.mu.Unlock()
		f.cfg.Audit.Write(w.Call, "proposal_yes_early", map[string]any{"act": w.ID, "text": text})
		return "Program note: Sami said yes before he had heard the whole proposal, so nothing was sent. Say the proposal again, word for word, and wait for his answer.", ""
	case voiceDone:
		n := f.dropLocked(w, "Sami never heard the proposal to its end", false)
		f.mu.Unlock()
		if n != nil {
			f.note(n)
		}
		return "Program note: the proposed " + what + " was dropped and nothing was sent: Sami never heard the whole proposal. Make the call again if he still wants it.", ""
	}
	f.mu.Unlock()
	return "", ""
}

// turnActOf is act id as a write of Sami's turn.
func (f *Functions) turnActOf(id string) (turnAct, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w := f.findLocked(id); w != nil {
		return w.turn(), true
	}
	return turnAct{}, false
}

// findLocked is act id, or nil. f.mu is held.
func (f *Functions) findLocked(id string) *act {
	for _, w := range f.acts {
		if w.ID == id {
			return w
		}
	}
	return nil
}

// stateLocked is w's state: the queue's once committed. f.mu is held.
func (f *Functions) stateLocked(w *act) string {
	if w.State != stateCommitted {
		return w.State
	}
	items := f.queue.Items()
	for i := range items {
		if items[i].Act == w.ID {
			return items[i].State
		}
	}
	return StateQueued
}

// pendingRow is the pending proposal as the page shows it, and what it
// waits for: "heard" until Sami has heard it to its end, then "yes" in
// confirm mode.
func (f *Functions) pendingRow() (queueRow, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.proposed
	if w == nil {
		return queueRow{}, false
	}
	waits := "heard"
	if f.mode != PostAtOnce && !w.HeardAt.IsZero() {
		waits = "yes"
	}
	return queueRow{Act: w.ID, Title: w.Title, Summary: w.Summary, State: StateProposed, Waits: waits}, true
}

// sentences are the words of the proposals made in the last half hour:
// the claim check does not take a proposal the voice says for a claim.
func (f *Functions) sentences() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, w := range f.acts {
		if time.Since(w.At) < 30*time.Minute {
			out = append(out, w.words)
		}
	}
	return out
}

// stripSentences is text's words (normWords) without each run of them that
// is a proposal's sentence, and without a start of one that ends them (a
// speech still saying it).
func stripSentences(text string, sentences [][]string) string {
	words := wordsOf(text)
	for _, s := range sentences {
		if len(s) == 0 {
			continue
		}
		for i := 0; i+len(s) <= len(words); {
			if slices.Equal(words[i:i+len(s)], s) {
				words = slices.Delete(words, i, i+len(s))
				continue
			}
			i++
		}
		for k := min(len(s)-1, len(words)); k >= 2; k-- {
			if slices.Equal(words[len(words)-k:], s[:k]) {
				words = words[:len(words)-k]
				break
			}
		}
	}
	return strings.Join(words, " ")
}

// PageUndo takes back, from the page's button, the pending proposal act
// (dropped, nothing sent) or a write still in its undo time (cancelled).
func (f *Functions) PageUndo(id string) (Pending, error) {
	f.mu.Lock()
	if w := f.proposed; w != nil && w.ID == id {
		f.dropLocked(w, "Sami pressed undo on the screen", true)
		p := w.view(StateCancelled)
		f.mu.Unlock()
		return p, nil
	}
	f.mu.Unlock()
	return f.queue.Undo(id)
}

// NamedAsks are the asks text names: by two words or more of the names of
// one ask read to the model (its issue's title, its question, its
// documents), one of them a word no other ask's names hold. "the rollback
// plan" names the rollback plan's ask; "the mobile app", which two asks
// share, names neither.
func (f *Functions) NamedAsks(text string) []string {
	said := nameStems(text)
	f.mu.Lock()
	defer f.mu.Unlock()
	stems := make(map[string]map[string]bool, len(f.snaps))
	holders := map[string]int{}
	for id := range f.snaps {
		s := f.snaps[id]
		st := nameStems(strings.Join(s.names(), " "))
		stems[id] = st
		for w := range st {
			holders[w]++
		}
	}
	var out []string
	for id, st := range stems {
		n, own := 0, false
		for w := range st {
			if said[w] {
				n++
				own = own || holders[w] == 1
			}
		}
		if n >= 2 && own {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// titleOf is the title of ask id as read to the model, or "the ask".
func (f *Functions) titleOf(id string) string {
	if s, ok := f.snapshot(id); ok && s.Title != "" {
		return s.Title
	}
	return "the ask"
}

// onTarget are the asks read to the model that are on issue key (a
// comment's target) or, with key empty, that session wrote (a message's),
// and the first one's title.
func (f *Functions) onTarget(key, session string) (title string, asks []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.snaps {
		s := f.snaps[id]
		if key != "" && strings.EqualFold(s.IssueKey, key) || key == "" && session != "" && s.Session == session {
			asks = append(asks, id)
		}
	}
	slices.Sort(asks)
	if len(asks) > 0 {
		title = f.snaps[asks[0]].Title
	}
	return title, asks
}

// undoLine is an undo's result: line, the server's, names the act it
// touched.
func undoLine(status tools.Status, id, line string) tools.Result {
	out := map[string]string{"say": "Tell Sami this, in one sentence."}
	if id != "" {
		out["act"] = id
	}
	if status == tools.StatusOK {
		out["outcome"] = line
	} else {
		out["error"] = line
	}
	return jsonOut(status, out)
}

// undo takes back one write, once per utterance of Sami's: act, or with
// none his newest write in any state. A proposal is dropped and a write in
// its undo time cancelled, at once; a sent comment or message is taken
// back through a new proposal to delete or withdraw it; anything else is
// refused, and an act that does not exist is never replaced by another.
func (f *Functions) undo(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Act string `json:"act"`
	}
	_ = decode(call, &args)
	want := strings.ToLower(strings.TrimSpace(args.Act))
	key := "call " + call.ID
	if !call.HeardTo.IsZero() {
		key = "heard " + call.HeardTo.Format(time.RFC3339Nano)
	}
	now := time.Now()
	f.mu.Lock()
	for k, at := range f.undos {
		if now.Sub(at) > time.Hour {
			delete(f.undos, k)
		}
	}
	if _, spent := f.undos[key]; spent {
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, "", "Nothing was taken back: Sami's words already made one undo, and one request makes one undo. Ask him which other write he wants taken back.")
	}
	f.undos[key] = now
	var w *act
	switch {
	case want != "":
		w = f.findLocked(want)
	case len(f.acts) > 0:
		w = f.acts[len(f.acts)-1]
	}
	if w == nil {
		f.mu.Unlock()
		if want != "" {
			return undoLine(tools.StatusRefused, "", "Nothing was taken back: no write from this voice is "+want+". Tell Sami what his newest write is, and ask which one he means.")
		}
		return undoLine(tools.StatusRefused, "", "Nothing was taken back: no write was proposed or made from this voice.")
	}
	what := w.Summary + " on " + w.Title
	switch f.stateLocked(w) {
	case StateProposed:
		f.dropLocked(w, "Sami took it back", true)
		f.mu.Unlock()
		return undoLine(tools.StatusOK, w.ID, "Dropped the proposed "+what+": nothing was sent.")
	case StateDropped:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The proposed "+what+" was already dropped: nothing was sent.")
	case StateQueued:
		_, err := f.queue.Undo(w.ID)
		f.mu.Unlock()
		if err != nil {
			return undoLine(tools.StatusRefused, w.ID, "Nothing was taken back: the "+what+" is being sent now.")
		}
		f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "title": w.Title})
		return undoLine(tools.StatusOK, w.ID, "Cancelled the "+what+": nothing was sent.")
	case StateSending:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" is being sent now, and cannot be taken back.")
	case StateFailed:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" did not go through, so there is nothing to take back.")
	case StateUnknown:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" may or may not have reached Dispatch, and the voice cannot take it back: Sami should check it in Dispatch.")
	case StateCancelled:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" was already cancelled: nothing was sent.")
	}
	var back *act
	switch {
	case w.TakenBack:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" was already taken back.")
	case w.Kind == "comment":
		back = f.deletionLocked(w)
	case w.Kind == "ask_agent" || w.Kind == "tell_agent":
		back = f.withdrawalLocked(w)
	default:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" already went out; Dispatch cannot take it back.")
	}
	f.mu.Unlock()
	return f.propose(ctx, call, back)
}

// deletionLocked is the proposal to delete sent comment w. f.mu is held.
func (f *Functions) deletionLocked(w *act) *act {
	d, made := f.cfg.Dispatch, w.Made
	del := &act{Kind: kindDelete, Target: w.ID, AskID: w.AskID, asks: slices.Clone(w.asks), Title: w.Title, Summary: "deletion of your comment",
		Issue: w.Issue, Text: w.Text, verbs: phrases("delete"),
		Sentence: endSentence("Ready to delete your comment on " + spokenTitle(w.Title) + ": " + quoted(w.Text))}
	del.send = func(ctx context.Context) error {
		if err := d.DeleteComment(ctx, made); err != nil {
			return err
		}
		f.mu.Lock()
		w.TakenBack = true
		f.mu.Unlock()
		return nil
	}
	return del
}

// withdrawalLocked is the proposal to withdraw sent message w: Dispatch
// deletes only issue messages, so a direct message is taken back with a
// reply in its conversation. f.mu is held.
func (f *Functions) withdrawalLocked(w *act) *act {
	d, made, session, body := f.cfg.Dispatch, w.Made, w.Session, f.signed(withdrawText)
	wd := &act{Kind: kindWithdraw, Target: w.ID, asks: slices.Clone(w.asks), Title: w.Title, Summary: "withdrawal of your message",
		Session: w.Session, Text: withdrawText, verbs: phrases("withdraw"),
		Sentence: endSentence("Ready to withdraw your message to the agent on " + spokenTitle(w.Title) + ", " + quoted(w.Text) + ", by telling it: " + quoted(withdrawText))}
	wd.send = func(ctx context.Context) error {
		sent, err := d.SendToAgent(ctx, session, body, "aside", made)
		if err != nil {
			return err
		}
		if sent.State == "failed" {
			return fmt.Errorf("%w: the withdrawal could not reach the session: %s", errNotSent, cut(Plain(sent.Error), 200))
		}
		f.mu.Lock()
		w.TakenBack = true
		f.mu.Unlock()
		return nil
	}
	return wd
}
