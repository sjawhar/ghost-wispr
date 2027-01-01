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
// program says it to Sami itself, in a clip of its own (Call.present;
// round 9): what the voice says of it decides nothing. Sami's words never
// authorize a write by what they say about it: in confirm mode only a
// plain yes he began after he heard that clip to its end commits it
// (judgeYes), and in at-once mode it leaves when the queue's undo time
// after he heard it ends.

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
// word in the program's clip of it.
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
	// Sentence is what the program says to Sami in its clip of it
	// (Call.present); words are its words (normWords), whose claim the
	// claim check does not take for the voice's (sentences); content is
	// its words without its number: what Sami hears of what it does. verbs
	// are the action words a plain yes may hold besides its affirmatives.
	Sentence string
	words    []string
	content  []string
	verbs    [][]string
	// At is when it was proposed, HeardAt when the program's clip of its
	// sentence was heard to its end. begun is set once that clip began to
	// play: Sami may be hearing it. prompt counts the prompts of it heard
	// to their end: its clip, then each line that asked Sami to say yes
	// again (againLines); end is the last one's audible end on the page's
	// clock, and said its words. asking is set while a line that asks
	// again waits to be heard to its end, and againCount counts those lines
	// (againMost).
	At, HeardAt time.Time
	begun       bool
	prompt      int
	end         pageEnd
	said        string
	asking      bool
	againCount  int
	// route is the audio route of its conversation when its clip came up
	// to play, and routeGen that route's generation, once routed
	// (routeStart): it commits only while the page's route is still of
	// that generation (onRouteLocked; Sol's tenth review, finding 14).
	// readings is that route and each later reading of it the page gave
	// in that generation that differs from the one before: its yes is
	// timed by the highest threshold any of them gives with its prompt
	// clip's echo (maxThreshold), so T never falls for it, and the commit
	// compares the yes with that T under its own lock (Functions.answered;
	// Sol's eleventh review, finding 14).
	route    pageRoute
	routeGen int64
	routed   bool
	readings []pageRoute
	// answers is Sami's utterances for it, in the order his speech-to-text
	// ended them, not yet judged: one queue, whether a prompt of it was
	// ready for an answer when each came or not (queueAnswer). One drain
	// at a time, while draining is set, judges them in that order, one at
	// a time, each decided before the next is taken (Call.drainAnswers;
	// Sol's eleventh review, finding 9).
	answers  []utterance
	draining bool
	// State is StateProposed, StateDropped (with Why) or stateCommitted.
	State, Why string
	send       func(context.Context) error
	// Issue and Session are a comment's issue and a message's session;
	// Text is the free text it sends, without its signature; agent is the
	// title of what a message's agent works on, if known.
	Issue, Session, Text string
	agent                string
	// Made is the comment's or the message's id, once sent; Delivery is
	// what the relay settled of a message or a withdrawal; undelivered is
	// set on a withdrawal Dispatch keeps but has not delivered yet; TakenBack
	// is set once a deletion of it was sent, or a withdrawal of it was
	// delivered.
	Made, Delivery string
	undelivered    bool
	TakenBack      bool
	// Target is the act a deletion or a withdrawal takes back; backing is,
	// on the act taken back, the deletion or withdrawal of it proposed
	// last: one take-back of an act at a time (backingLocked).
	Target, backing string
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
// program says and what is written are this, word for word.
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

// digitRun is a number on its own: a run of digits, or one written with
// thousands separators ("4,108"), which is one number.
var digitRun = regexp.MustCompile(`\b[0-9]{1,3}(?:,[0-9]{3})+\b|\b[0-9]+\b`)

// spokenDigits is s with each number on its own in words: "4,108" is
// "four thousand one hundred eight", never "four,one hundred eight".
func spokenDigits(s string) string {
	return digitRun.ReplaceAllStringFunc(s, func(d string) string {
		n, err := strconv.Atoi(strings.ReplaceAll(d, ",", ""))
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

// spokenTitle is an issue title as a proposal says it. Its signs are said
// first (spokenSigns), as speakable trims a leading "-".
func spokenTitle(title string) string {
	if t := spokenDigits(speakable(spokenSigns(Plain(title)))); t != "" {
		return t
	}
	return "this ask"
}

var (
	plusSign  = regexp.MustCompile(`(^|[\s(\[])\+([0-9])`)
	minusSign = regexp.MustCompile(`(^|[\s(\[])[-−]([0-9])`)
	signWords = strings.NewReplacer("%", " percent", "<", " less than ", ">", " more than ", "=", " equals ", "&", " and ")
)

// spokenSigns is s with the signs the word match drops (normWords) said in
// words: a number's sign at the start of a word ("+5" is "plus 5", "-5"
// and "−5" are "minus 5"), "%", the comparisons and "&". "Use +5" and
// "Use -5" then never sound the same.
func spokenSigns(s string) string {
	s = plusSign.ReplaceAllString(s, "${1}plus $2")
	s = minusSign.ReplaceAllString(s, "${1}minus $2")
	return signWords.Replace(s)
}

// maxQuestionWords bounds an ask's question as a proposal names it: Sami
// must hear the whole proposal before his yes counts, so every word of it
// costs him time.
const maxQuestionWords = 12

// questionWords are an ask's question q as a proposal says it, word by
// word: said as a title is (spokenTitle), each word with the marks next to
// it; a run of marks alone, which the word match drops, is no word.
func questionWords(q string) []string {
	return slices.DeleteFunc(strings.Fields(spokenDigits(speakable(spokenSigns(Plain(q))))), func(w string) bool { return wordKey(w) == "" })
}

// wordKey is word w as the word match takes it (normWords): lower case,
// its marks dropped.
func wordKey(w string) string { return strings.Join(wordsOf(w), " ") }

// keysAt reports whether ws holds the words of run, as the word match
// takes them, from its k-th word on.
func keysAt(ws []string, k int, run []string) bool {
	if k < 0 || k+len(run) > len(ws) {
		return false
	}
	for j := range run {
		if wordKey(ws[k+j]) != wordKey(run[j]) {
			return false
		}
	}
	return true
}

// sharedLead is how many words a and b begin with alike, as the word match
// takes them.
func sharedLead(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && wordKey(a[n]) == wordKey(b[n]) {
		n++
	}
	return n
}

// spokenQuestion is an ask's question as a proposal names it by its start
// (questionWords): cut at a word to at most maxQuestionWords words, marked
// with "…" when cut, its double quotes made single, since the proposal
// quotes it; "" for none. Functions.askName says it only when it tells the
// ask apart from every other ask read to Sami on its issue.
func spokenQuestion(q string) string {
	words := questionWords(q)
	if len(words) > maxQuestionWords {
		words = append(words[:maxQuestionWords:maxQuestionWords], "…")
	}
	return strings.ReplaceAll(strings.Join(words, " "), `"`, "'")
}

var docExtension = regexp.MustCompile(`\.[A-Za-z0-9]{1,5}$`)

// spokenDoc is a document's name as a proposal says it: no extension, its
// signs in words (spokenSigns), and words for its dashes, underscores and
// numbers ("release-notes.md" is "release notes").
func spokenDoc(name string) string {
	n := spokenSigns(docExtension.ReplaceAllString(strings.TrimSpace(name), ""))
	n = strings.NewReplacer("-", " ", "_", " ", "/", " ", ".", " ").Replace(n)
	return spokenDigits(strings.Join(strings.Fields(n), " "))
}

// docMark is a mark of a document's name, as a proposal says it
// (spokenDoc), that carries meaning the word match drops and that the
// voice may say in other words or leave out ("+" of "C++ guide.md"), or "":
// letters, digits, spaces and the marks of punctuation carry none. A review
// of such a document is refused: Sami could not be sure which document he
// decides on (Sol's sixth review).
func docMark(name string) string {
	for _, r := range spokenDoc(name) {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsSpace(r) && !strings.ContainsRune(`.,;:!?()[]{}'"’‘“”…`, r) {
			return string(r)
		}
	}
	return ""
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
// speaker, can never be taken for Sami's yes. It is short: Sami must hear
// it to its end before his yes counts, and any other answer drops the
// proposal, as the instructions tell the voice.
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
		return "Do you want it deleted?"
	case kindWithdraw:
		return "Do you want it withdrawn?"
	}
	return "Do you want it sent?"
}

// leaves is how the function descriptions tell the voice a proposal
// leaves.
func (f *Functions) leaves() string {
	say := " Nothing is sent by the call: its result gives the proposal, a sentence the program says to Sami itself, in its own voice, as soon as the call returns. Say nothing after the call: no word of yours, not the proposal again. Never ask Sami to confirm a write yourself: once he has asked for it, call the function; its proposal is the only confirmation."
	if f.mode == PostAtOnce {
		return say + " The program sends it " + f.queue.Wait().String() + " after Sami has heard it to its end, unless he says undo; never say it was sent until the program's outcome line says so."
	}
	return say + " The program hears his answer, and sends it only when he says a plain yes after he heard it to its end; never say it was sent until the program's outcome line says so."
}

// sameWords is how far back a proposal that sounds like a new one is
// looked for: the claim check's half hour (sentences).
const sameWords = 30 * time.Minute

// effect is what a write does, to tell apart proposals that sound the
// same: what it sends and where, not when its ask was read.
type effect struct {
	Kind, Verdict, AskID, Issue, Session, Target, Summary, Text string
}

func (w *act) effect() effect {
	return effect{w.Kind, w.Verdict, w.AskID, w.Issue, w.Session, w.Target, w.Summary, w.Text}
}

// soundsLikeLocked is a proposal of the last sameWords whose words, its
// number aside, are w's while it does something else, or nil: Sami could
// not tell by ear which of the two a late playback or his yes is for.
// f.mu is held.
func (f *Functions) soundsLikeLocked(w *act) *act {
	e := w.effect()
	for _, o := range f.acts {
		if time.Since(o.At) < sameWords && slices.Equal(o.content, w.content) && o.effect() != e {
			return o
		}
	}
	return nil
}

// takeBackStates are how a take-back that holds its act is told.
var takeBackStates = map[string]string{StateProposed: "proposed", StateQueued: "waiting in its undo time", StateSending: "being sent",
	StateSent: "sent", StateUnknown: "sent, and Dispatch's answer never came"}

// backingLocked says why act t cannot be taken back again now, or "": it
// was taken back, or a deletion or withdrawal of it is proposed, waits in
// its undo time, is being sent, or was or may have been sent. One that was
// dropped, failed or was cancelled frees it. f.mu is held.
func (f *Functions) backingLocked(t *act) string {
	what := t.Summary + " on " + t.Title
	if t.TakenBack {
		return "the " + what + " was already taken back."
	}
	b := f.findLocked(t.backing)
	if b == nil {
		return ""
	}
	if st, held := takeBackStates[f.stateLocked(b)]; held {
		return "a take-back of the " + what + " is already " + st + ": one take-back of a write at a time."
	}
	return ""
}

// propose makes w the pending proposal of the call that ctx runs: it
// replaces the proposal before it, which is dropped. Its sentence begins
// with its number ("Proposal three."), and the program says it to Sami
// itself once the call returns (Call.present): the result tells the voice
// to say nothing after it. A call cancelled, a voice that is stopping, a
// proposal that would sound like another of the last half hour that does
// something else, or a second take-back of one act, proposes nothing.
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
	sentence := w.Sentence + " " + f.ending(w.Kind)
	w.content = wordsOf(sentence)
	if same := f.soundsLikeLocked(w); same != nil {
		id := same.ID
		f.mu.Unlock()
		f.cfg.Audit.Write(call.ID, "refused_same_words", map[string]any{"function": call.Name, "kind": w.Kind, "ask": w.AskID, "same_as": id, "sentence": sentence})
		return jsonOut(tools.StatusRefused, map[string]string{
			"error": "Nothing was proposed: this proposal would sound the same as " + id + "'s, which does something else, so Sami could not tell by ear which one he answers.",
			"say":   "Tell Sami this one has to be done in Dispatch: by voice it would sound the same as an earlier proposal that does something else."})
	}
	var target *act
	if w.Target != "" {
		target = f.findLocked(w.Target)
	}
	if target != nil {
		if why := f.backingLocked(target); why != "" {
			f.mu.Unlock()
			return undoLine(tools.StatusRefused, target.ID, "Nothing was proposed: "+why)
		}
	}
	f.nActs++
	w.ID = "w" + strconv.Itoa(f.nActs)
	w.Conv, w.Call, w.At, w.State = ref.conv, call.ID, time.Now(), StateProposed
	w.Sentence = "Proposal " + spokenNumber(f.nActs) + ". " + sentence
	w.words = wordsOf(w.Sentence)
	if target != nil {
		target.backing = w.ID
	}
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
		"say": "The program says this proposal to Sami itself now, in its own voice. Say nothing after it, not even the proposal: wait for his answer, which the program hears. Nothing is sent yet: never say that it was sent, answered or approved until the program's outcome line says so."})
}

// dropLocked ends proposal w unsent, for why, while its call is live, and
// is the note the caller sends, or nil. A proposal Sami heard to its end,
// or was hearing (the program's clip of it had begun), gives an undone
// note, so that the program tells him it was not sent, whether or not the
// engine speaks of it; others are as endedLocked has them. f.mu is held.
func (f *Functions) dropLocked(w *act, why string, byHim bool) *Note {
	n := f.endedLocked(w, why, byHim)
	if n == nil && (!w.HeardAt.IsZero() || w.begun) {
		n = &Note{Kind: "undone", Act: w.ID, Ask: w.AskID, Title: w.Title, Text: "the proposed " + w.Summary + " was not sent: " + why}
	}
	return n
}

// endedLocked ends proposal w unsent, for why; the note of one Sami heard
// is its callers' (dropLocked, callEndedLocked). In at-once mode, where
// no yes of Sami's is awaited that would tell him, a drop he did not ask
// for (byHim) gives a failure note for the page and the voice, which the
// caller sends. f.mu is held.
func (f *Functions) endedLocked(w *act, why string, byHim bool) *Note {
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

// commitLocked hands proposal w to the queue, to leave after wait, as the
// write it is (its verdict too). f.mu is held: no undo sees it between its
// proposal and the queue.
func (f *Functions) commitLocked(w *act, wait time.Duration, by string) error {
	v := w.view(StateQueued)
	if _, err := f.queue.add(&v, wait, w.send); err != nil {
		w.State, w.Why = StateDropped, err.Error()
		f.cfg.Audit.Write(w.Call, "proposal_dropped", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "why": err.Error()})
		return err
	}
	w.State = stateCommitted
	f.cfg.Audit.Write(w.Call, "proposal_committed", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "by": by, "wait_ms": wait.Milliseconds()})
	return nil
}

// heldProposal is the pending proposal as the call asks Sami about it:
// its act, its sentence (the program's clip of it: Call.present), and the
// action words a plain yes may hold besides its affirmatives (verbs).
// heard is set once a prompt of it was heard to its end: its clip, then
// each line that asked Sami to say yes again; prompt counts them, end is
// the last one's audible end on the page's clock, and said its words.
// asking is set while a line that asks again waits to be heard. route is
// the audio route its clip came up to play on, once routed: its yes is
// timed by that route's threshold (act.route).
type heldProposal struct {
	id, sentence, said string
	verbs              [][]string
	heard, asking      bool
	prompt             int
	end                pageEnd
	route              pageRoute
	routed             bool
	readings           []pageRoute
}

// proposalOf is the pending proposal of conversation conv, if any.
func (f *Functions) proposalOf(conv string) (heldProposal, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.proposed
	if w == nil || w.Conv != conv {
		return heldProposal{}, false
	}
	return w.heldOf(), true
}

// heldOf is w as the call asks Sami about it. f.mu is held.
func (w *act) heldOf() heldProposal {
	return heldProposal{id: w.ID, sentence: w.Sentence, said: w.said, verbs: w.verbs, heard: w.prompt > 0, asking: w.asking,
		prompt: w.prompt, end: w.end, route: w.route, routed: w.routed, readings: slices.Clone(w.readings)}
}

// queueAnswer puts utterance u of Sami's at the end of the answers of
// the pending proposal of conversation conv, whether a prompt of it is
// ready for his answer or not: one queue, in the order his speech-to-text
// ended them (Sol's eleventh review, finding 9: an answer judged at once
// overtook an older one held for the prompt). It reports whether a
// proposal waits, and whether the caller starts the drain that judges
// them (Call.drainAnswers): a prompt is ready and no drain runs. Under one
// hold of f.mu with the readiness, as the drain's take is (nextAnswer)
// and the start by the prompt's mark (clipHeard): at most one drain runs,
// and none leaves an answer behind.
func (f *Functions) queueAnswer(conv string, u utterance) (ok, drain bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.proposed
	if w == nil || w.Conv != conv {
		return false, false
	}
	w.answers = append(w.answers, u)
	return true, w.startDrainLocked()
}

// startDrainLocked reports whether the caller starts the drain of w's
// answers, and marks it running: a prompt of w is ready for an answer,
// answers wait, and no drain runs. f.mu is held.
func (w *act) startDrainLocked() bool {
	if w.draining || w.prompt == 0 || w.asking || len(w.answers) == 0 {
		return false
	}
	w.draining = true
	return true
}

// nextAnswer takes the oldest answer of proposal id of conversation conv
// for its drain, with the proposal as it is now, while it is pending and
// a prompt of it is ready for an answer; else it ends the drain (ok
// false): the next prompt heard, or the next answer, starts another.
func (f *Functions) nextAnswer(conv, id string) (p heldProposal, u utterance, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.pendingLocked(conv, id)
	if w == nil {
		if w = f.findLocked(id); w != nil {
			w.draining = false
		}
		return heldProposal{}, utterance{}, false
	}
	if w.prompt == 0 || w.asking || len(w.answers) == 0 {
		w.draining = false
		return heldProposal{}, utterance{}, false
	}
	u = w.answers[0]
	w.answers = w.answers[1:]
	return w.heldOf(), u, true
}

// waitsFor reports whether w, the pending proposal, waits for its prompt
// clip of kind: its own clip (clipProposal) until it was heard, the line
// that asks again (clipAgain) while one was asked for and not heard.
// Functions.mu is held.
func (w *act) waitsFor(kind string) bool {
	if kind == clipAgain {
		return w.asking
	}
	return w.prompt == 0 && !w.asking
}

// pendingLocked is proposal id of conversation conv when it is the
// pending one, or nil. f.mu is held.
func (f *Functions) pendingLocked(conv, id string) *act {
	if w := f.proposed; w != nil && w.ID == id && w.Conv == conv {
		return w
	}
	return nil
}

// promptWaits reports whether proposal id of conversation conv still
// waits for its prompt clip of kind (act.waitsFor): it is the pending
// proposal, and the clip is the one it waits for. A clip queued, or
// playing, for a proposal replaced, dropped or answered since asks Sami
// about no proposal, and a yes to it must not answer another (Sol's
// seventh and eighth reviews).
func (f *Functions) promptWaits(conv, id, kind string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.pendingLocked(conv, id)
	return w != nil && w.waitsFor(kind)
}

// clipBegun takes the program's clip of proposal id of conversation conv
// as begun: Sami may be hearing it, so a drop from now on tells him it was
// not sent (dropLocked).
func (f *Functions) clipBegun(conv, id string) {
	f.mu.Lock()
	if w := f.pendingLocked(conv, id); w != nil && w.waitsFor(clipProposal) {
		w.begun = true
	}
	f.mu.Unlock()
}

// routeChanged is why a proposal drops when its page's audio route changed
// after its clip came up to play (setRoute).
const routeChanged = "the audio route changed after the program began to say it, so a yes to it could not be timed"

// routeChangingWhy is why a proposal drops when its page said that its
// audio route is changing (routeChanging).
const routeChangingWhy = "the page said its audio route was changing, so a yes to it could not be timed"

// noRoute is why a proposal drops when its page reported no audio route by
// the time its clip came up to play (routeStart).
const noRoute = "the page reported no audio route, so a yes to it could not be timed"

// routeState is one conversation's audio route as its page reported it
// (setRoute): the route, once a route report came (routed), its
// generation, and whether the page said it is changing and its new route
// has not come yet (changing). It is one record under f.mu, with the
// proposals: the snapshot a proposal takes as its clip comes up to play
// (routeStart), the check of each commit (onRouteLocked), and each change
// (setRoute, routeChanging) read and write it under that one lock, so no
// answer reads one route and commits under another (Sol's tenth review,
// finding 14: the route and its generation were published under two).
//
// reads counts the readings that changed the route's latencies, whatever
// their generation: an outcome note's line is heard only if none came
// while it played (routeMark; Sol's eleventh review, finding 16).
type routeState struct {
	route    pageRoute
	gen      int64
	routed   bool
	changing bool
	reads    int64
}

// routeMark is a conversation's audio route as a line of the program's
// began to play: its generation, its count of readings, and whether the
// page said it is changing (Functions.routeMark).
type routeMark struct {
	gen, reads int64
	changing   bool
}

// routeMark is conversation conv's route mark now.
func (f *Functions) routeMark(conv string) routeMark {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.routeMarkLocked(conv)
}

// routeMarkLocked is routeMark with f.mu held.
func (f *Functions) routeMarkLocked(conv string) routeMark {
	st := f.routes[conv]
	if st == nil {
		return routeMark{}
	}
	return routeMark{gen: st.gen, reads: st.reads, changing: st.changing}
}

// routeStateLocked is conversation conv's audio route, made empty when it
// has none. f.mu is held.
func (f *Functions) routeStateLocked(conv string) *routeState {
	if f.routes == nil {
		f.routes = map[string]*routeState{}
	}
	st := f.routes[conv]
	if st == nil {
		st = &routeState{}
		f.routes[conv] = st
	}
	return st
}

// routeStart takes the program's clip of proposal id of conversation conv
// as coming up to play, on the audio route the page reported last: it
// keeps a snapshot of that route and its generation, once, whose
// threshold times a yes to it (Call.judge), and a yes to it commits only
// while the route is of that generation (onRouteLocked). With no route
// reported, one whose microphone's track is not live, or one the page
// said is changing, no yes to it can be timed, so it drops unplayed, and
// its note plays "Not sent. I cannot time a yes on this audio route." in
// both modes (reasonRoute; Sol's ninth review, finding 4). It returns the
// line the voice must be told, or "".
func (f *Functions) routeStart(conv, id string) string {
	f.mu.Lock()
	w := f.pendingLocked(conv, id)
	if w == nil || !w.waitsFor(clipProposal) || w.routed {
		f.mu.Unlock()
		return ""
	}
	if st := f.routes[conv]; st != nil && st.routed && !st.changing && st.route.live {
		w.route, w.routeGen, w.routed = st.route, st.gen, true
		w.readings = []pageRoute{st.route}
		f.mu.Unlock()
		return ""
	}
	n, line := f.routeDropLocked(w, noRoute)
	n.Reason = reasonRoute
	f.mu.Unlock()
	f.note(n)
	return line
}

// setRoute makes the audio route of conversation conv's page next(the
// route it had), from a route report (report) or a latency message, and
// returns its generation, whether it changed, and the route. The first
// report, a report after the page said the route is changing, and each
// change of its devices or their processing (pageRoute.same) start a new
// generation; before the first report, and while the page said the route
// is changing, a latency message only sets the latencies. A proposal whose
// clip came up to play on an older generation drops in the same hold of
// f.mu (Sol's tenth review, finding 14): the threshold its yes is timed by
// was set for that route. A reading of the same generation that differs
// is kept with the pending proposal's readings: its yes is timed by the
// highest threshold of any of them (maxThreshold), so no reading lowers T
// for it, and one that raises T after its yes was judged holds the commit
// (Functions.answered; Sol's eleventh review, finding 14). Each reading
// that changes a latency is counted (routeState.reads). It returns the
// line the voice must be told, or "".
func (f *Functions) setRoute(conv string, report bool, next func(pageRoute) pageRoute) (gen int64, changed bool, route pageRoute, line string) {
	f.mu.Lock()
	st := f.routeStateLocked(conv)
	route = next(st.route)
	if route != st.route {
		st.reads++
	}
	if !report && (!st.routed || st.changing) {
		st.route = route
		gen = st.gen
		f.mu.Unlock()
		return gen, false, route, ""
	}
	changed = !st.routed || st.changing || !st.route.same(&route)
	if changed {
		st.gen++
	}
	st.route, st.routed, st.changing = route, true, false
	gen = st.gen
	var n *Note
	w := f.proposed
	switch {
	case w == nil || w.Conv != conv || !w.routed:
	case !f.onRouteLocked(w):
		n, line = f.routeDropLocked(w, routeChanged)
	case len(w.readings) == 0 || route != w.readings[len(w.readings)-1]:
		w.readings = append(w.readings, route)
	}
	f.mu.Unlock()
	f.note(n)
	return gen, changed, route, line
}

// routeChanging takes the page's word that its audio route is changing
// (page/app.js sends it on each event that can change it, before it looks
// the new route up): a new generation starts, no route is taken until the
// page's report of the new one comes (routeStart), and the pending
// proposal of conv drops, whether its clip came up to play or not (Sol's
// tenth review, finding 14: a play report came under the old route while
// the lookup of the new one was pending). It returns the new generation,
// and the line the voice must be told, or "".
func (f *Functions) routeChanging(conv string) (int64, string) {
	f.mu.Lock()
	st := f.routeStateLocked(conv)
	st.gen++
	st.changing = true
	gen := st.gen
	var n *Note
	line := ""
	if w := f.proposed; w != nil && w.Conv == conv {
		n, line = f.routeDropLocked(w, routeChangingWhy)
	}
	f.mu.Unlock()
	f.note(n)
	return gen, line
}

// routeNow is the audio route of conversation conv's page now, and whether
// the page reported one that is not changing.
func (f *Functions) routeNow(conv string) (pageRoute, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.routes[conv]
	if st == nil {
		return pageRoute{}, false
	}
	return st.route, st.routed && !st.changing
}

// promptRoute is the readings of the audio route the clip of proposal id
// of conversation conv came up to play on (routeStart: its snapshot
// first, then each later reading of that generation), while it is the
// pending proposal: the checks of its prompt clips take their capture
// allowance from the highest of them (Call.promptCheck), as the judge of
// the yes takes T.
func (f *Functions) promptRoute(conv, id string) ([]pageRoute, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.pendingLocked(conv, id)
	if w == nil || !w.routed {
		return nil, false
	}
	return slices.Clone(readingsOf(w.route, w.readings)), true
}

// onRouteLocked reports whether proposal w is on the audio route its clip
// came up to play on (routeStart): the page's route is still of that
// generation, live, and not changing. A yes, or in at-once mode the clip's
// end, commits it only then. f.mu is held.
func (f *Functions) onRouteLocked(w *act) bool {
	st := f.routes[w.Conv]
	return w.routed && st != nil && st.routed && !st.changing && st.route.live && st.gen == w.routeGen
}

// routeDropLocked drops proposal w for why, a fault of its page's audio
// route, and returns its note, which plays "Not sent." in both modes, and
// the line the voice must be told. f.mu is held.
func (f *Functions) routeDropLocked(w *act, why string) (*Note, string) {
	n := f.dropLocked(w, why, false)
	if n == nil {
		n = &Note{Kind: "undone", Act: w.ID, Ask: w.AskID, Title: w.Title, Text: "the proposed " + w.Summary + " was not sent: " + why}
	}
	return n, "Program note: the proposed " + w.Summary + " on " + w.Title + " was dropped and nothing was sent: " + why +
		". If Sami still wants it, make the call again: the program says its proposal itself."
}

// clipMark is what the mark of a prompt clip as heard did
// (Functions.clipHeard): why it was not marked, "" when it was, and drain
// when the caller starts the drain of the proposal's answers
// (Call.drainAnswers).
type clipMark struct {
	why   string
	drain bool
}

// clipHeard takes the prompt clip of kind of proposal id of conversation
// conv as heard to its end, with audible end e on the page's clock, and
// returns its prompt's number, which Sami's answer must be to (answered),
// or 0 when no answer is awaited, and what the mark did. Every condition
// of the mark is checked in the one hold of f.mu that makes it (Sol's
// eleventh review, findings 2, 3 and 8): the proposal still waits for this
// clip; e is placed (Sol's ninth review, finding 1); check, the call's,
// finds the call up, the line's own context not done (its deadline, a
// cut) and its stream unbroken since its first loud frame (Call.heardNow);
// and the page's route is of the generation the clip came up to play on and not
// changing (onRouteLocked: else the proposal drops). A check computed
// before the lock is no licence. Once marked, the prompt is ready for his
// answer, and the caller starts the drain of the answers queued for it
// (queueAnswer) when none runs. In at-once mode the proposal is committed
// instead, in the same hold: its undo time starts now, at its audible
// end, give or take the page's report. A nil check is a test's, whose
// clip has no line.
func (f *Functions) clipHeard(conv, id, kind string, e pageEnd, check func() string) (int, clipMark) {
	f.mu.Lock()
	w := f.pendingLocked(conv, id)
	switch {
	case w == nil || !w.waitsFor(kind):
		f.mu.Unlock()
		return 0, clipMark{why: "the proposal it asks about no longer waits for it"}
	case !e.ok:
		f.mu.Unlock()
		return 0, clipMark{why: "its audible end cannot be placed on the page's clock"}
	}
	if check != nil {
		if why := check(); why != "" {
			f.mu.Unlock()
			return 0, clipMark{why: why}
		}
	}
	if (f.mode == PostAtOnce || w.routed) && !f.onRouteLocked(w) {
		n, _ := f.routeDropLocked(w, routeChanged)
		f.mu.Unlock()
		f.note(n)
		return 0, clipMark{why: routeChanged}
	}
	w.prompt++
	w.end, w.asking, w.said = e, false, w.Sentence
	if kind == clipAgain {
		w.said = againLine(w.Kind)
	} else {
		w.HeardAt = time.Now()
	}
	heard, prompt := w.prompt, w.prompt
	queued := len(w.answers)
	var n *Note
	var mark clipMark
	if f.mode == PostAtOnce {
		f.proposed = nil
		prompt, w.answers = 0, nil
		if err := f.commitLocked(w, f.queue.Wait(), "heard, in at-once mode"); err != nil {
			n = &Note{Kind: "failed", Act: w.ID, Ask: w.AskID, Title: w.Title, Text: "the proposed " + w.Summary + " was not sent: " + err.Error()}
		}
	} else {
		mark.drain = w.startDrainLocked()
	}
	f.mu.Unlock()
	f.cfg.Audit.Write(w.Call, "proposal_heard", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "clip": kind, "prompt": heard,
		"end_ok": e.ok, "end_lo": e.lo.sec(), "end_hi": e.hi.sec(), "held": queued})
	f.note(n)
	return prompt, mark
}

// clipLost drops proposal id of conversation conv when its prompt clip of
// kind, which it waits for, ended before Sami heard it to its end, for why
// (cut, failed, the call ended), and returns the line the voice must be
// told: Sami never heard that prompt, and no yes of his can answer it.
func (f *Functions) clipLost(conv, id, kind, why string) string {
	f.mu.Lock()
	w := f.pendingLocked(conv, id)
	if w == nil || !w.waitsFor(kind) {
		f.mu.Unlock()
		return ""
	}
	what := "the program's clip of it"
	if kind == clipAgain {
		what = "the line that asked Sami to say yes again"
	}
	n := f.dropLocked(w, what+" did not play to its end: "+why, false)
	line := "Program note: the proposed " + w.Summary + " on " + w.Title + " was dropped and nothing was sent: " + what +
		" did not play to its end, so Sami did not hear it whole. If he still wants it, make the call again: the program says its proposal itself."
	f.mu.Unlock()
	f.note(n)
	return line
}

// unanswered drops proposal id of conversation conv when no clear answer
// of Sami's to its prompt-th prompt began within answerWindow after its
// audible end (Call.armAnswer), and returns the line the voice must be
// told; its undone note plays "Not sent." A proposal answered, asked again
// or replaced since is left as it is.
func (f *Functions) unanswered(conv, id string, prompt int) string {
	f.mu.Lock()
	w := f.pendingLocked(conv, id)
	if w == nil || w.prompt != prompt || w.asking {
		f.mu.Unlock()
		return ""
	}
	why := "Sami gave no clear answer within " + spokenNumber(int(answerWindow/time.Second)) + " seconds after the program asked him"
	n := f.dropLocked(w, why, false)
	line := "Program note: the proposed " + w.Summary + " on " + w.Title + " was dropped and nothing was sent: " + why +
		". If he still wants it, make the call again: the program says its proposal itself."
	f.mu.Unlock()
	f.cfg.Audit.Write(w.Call, "proposal_unanswered", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "prompt": prompt})
	f.note(n)
	return line
}

// voiceAgain is why a proposal is dropped when the voice's audio plays
// after the program began to say it, before Sami answers (confirm mode).
const voiceAgain = "the voice spoke while it waited for Sami's answer, so a later yes could answer that instead"

// voiceAfter takes the start of a speech of the voice's audio in
// conversation conv. In confirm mode it drops the pending proposal once
// the program's clip of it began: the voice's audio is held while a
// proposal waits (Call.holdEngine), so audio of it now means the hold did
// not keep it back, and a yes could answer its words. It returns the line
// the voice must be told.
func (f *Functions) voiceAfter(conv string) string {
	f.mu.Lock()
	w := f.proposed
	if f.mode == PostAtOnce || w == nil || w.Conv != conv || !w.begun && w.prompt == 0 {
		f.mu.Unlock()
		return ""
	}
	n := f.dropLocked(w, voiceAgain, false)
	line := "Program note: the proposed " + w.Summary + " on " + w.Title + " was dropped and nothing was sent: " + voiceAgain +
		". If Sami still wants it, make the call again, and say nothing after it: the program says its proposal itself."
	f.mu.Unlock()
	f.note(n)
	return line
}

// undoRecord is what one utterance's undo did: when, and the line the
// voice was told, if any.
type undoRecord struct {
	at   time.Time
	line string
}

// spokenUndo takes Sami's plain spoken undo (plainUndo), text, heard at at
// in conversation conv, before any call of the voice's. It looks at his
// newest write first, and never past it (Sol's sixth review: the newest
// write still queued was taken, past a newer one cancelled on the screen):
// a proposal is dropped, and a write in its undo time cancelled, at once;
// a sent comment or message is left to the voice's undo call, which
// proposes to take it back; any other newest write is not taken back, and
// the voice is told why. It returns the line the voice must be told, the
// write it dropped, cancelled or could not take back (act: one Sami's turn
// speaks of, so that "it already went out" is no false claim), and whether
// it answered the undo; the voice's undo call for the same words then
// takes nothing more (undos).
func (f *Functions) spokenUndo(conv, text string, at time.Time) (line, act string, done bool) {
	key := "heard " + at.Format(time.RFC3339Nano)
	f.mu.Lock()
	if len(f.acts) == 0 {
		f.mu.Unlock()
		return "", "", false
	}
	w := f.acts[len(f.acts)-1]
	what := w.Summary + " on " + w.Title
	var why string
	switch f.stateLocked(w) {
	case StateProposed:
		if w.Conv != conv {
			f.mu.Unlock()
			return "", "", false
		}
		n := f.dropLocked(w, "Sami said undo: "+quoted(cut(text, 200)), true)
		line = "Program note: Sami said undo, so the proposed " + what + " was dropped and nothing was sent. Tell him so in one sentence."
		f.undos[key] = undoRecord{at: at, line: line}
		f.mu.Unlock()
		f.cfg.Audit.Write(w.Call, "undone", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "title": w.Title, "by": "voice", "heard": text})
		f.note(n)
		return line, w.ID, true
	case StateQueued:
		p, err := f.queue.Undo(w.ID)
		if err != nil {
			why = "his newest write, the " + what + ", is being sent now, and cannot be taken back."
			break
		}
		line = "Program note: Sami said undo, so the " + p.Summary + " on " + p.Title + " was cancelled in its undo time and nothing was sent."
		f.undos[key] = undoRecord{at: at, line: line}
		f.mu.Unlock()
		f.cfg.Audit.Write(p.Call, "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "by": "voice", "heard": text})
		f.note(undoneNote(&p, "Sami said undo"))
		return line, w.ID, true
	case StateSent:
		if !takesBack(w.Kind) {
			why = "his newest write, the " + what + ", already went out, and Dispatch cannot take it back."
			break
		}
		if why = f.backingLocked(w); why == "" {
			f.mu.Unlock()
			return "", "", false
		}
	case StateSending:
		why = "his newest write, the " + what + ", is being sent now, and cannot be taken back."
	case StateFailed:
		why = "his newest write, the " + what + ", did not go through, so there is nothing to take back."
	case StateUnknown:
		why = "his newest write, the " + what + ", may or may not have reached Dispatch, and the voice cannot take it back: he should check it in Dispatch."
	case StateCancelled:
		why = "his newest write, the " + what + ", was already cancelled: nothing was sent."
	case StateDropped:
		why = "his newest write, the proposed " + what + ", was already dropped: nothing was sent."
	default:
		why = "his newest write, the " + what + ", cannot be taken back."
	}
	line = "Program note: Sami said undo, but nothing was taken back: " + why + " Tell him so in one sentence."
	f.undos[key] = undoRecord{at: at, line: line}
	f.mu.Unlock()
	f.cfg.Audit.Write(w.Call, "undo_refused", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "title": w.Title, "by": "voice", "heard": text, "why": why})
	return line, w.ID, true
}

// takesBack reports whether a sent write of kind can be taken back: a
// comment by its deletion, a message by its withdrawal.
func takesBack(kind string) bool {
	return kind == "comment" || kind == "ask_agent" || kind == "tell_agent"
}

// againMost is the most lines that ask Sami to say yes again to one
// proposal (VoiceAgentFull's change 5): a yes that still cannot be placed
// after the second's end drops it, and "Not sent." plays.
const againMost = 2

// againLines are the lines the program says itself, through its outcome
// lines (playLine: the chime input, never the voice's speech), when it
// cannot place Sami's plain yes after the margin past the prompt's audible
// end (judgeYes), by the proposal's kind; "" holds the line of every kind
// that is sent.
var againLines = map[string]string{"": "Say yes again to send it.", kindDelete: "Say yes again to delete it.", kindWithdraw: "Say yes again to withdraw it."}

// againLine is the line that asks Sami to say yes again to a proposal of
// kind.
func againLine(kind string) string {
	if line, ok := againLines[kind]; ok {
		return line
	}
	return againLines[""]
}

// answerOut is what Sami's answer did to a proposal (Functions.answered):
// the line the voice must be told, the act it committed, and the line the
// program must say itself to ask him to say yes again (againLines); each
// "" for none.
type answerOut struct {
	tell, committed, again string
}

// answered takes v, the verdict on an utterance of Sami's (judgeYes), as
// his answer to the prompt-th prompt of proposal id of conversation conv,
// in confirm mode, and returns what came of it. A plain yes placed after
// the margin past that prompt's audible end (answerYes) commits it, to
// leave at once. A plain yes the program cannot place so (answerUnsure)
// may answer part of it or be its echo: it neither commits nor drops it,
// and the program asks him to say yes again, once a line, at most
// againMost times; the next such yes drops it. Any other answer
// (answerOther) drops it. An answer to a prompt that is not the proposal's
// last, while a line that asks again waits, or for a proposal no longer
// pending, changes nothing: a yes needs a fresh prompt of the act it
// answers (Sol's eighth review, finding 5).
func (f *Functions) answered(conv, id string, prompt int, v *yesVerdict) answerOut {
	f.mu.Lock()
	w := f.pendingLocked(conv, id)
	if w == nil || w.prompt != prompt || w.asking || f.mode == PostAtOnce {
		f.mu.Unlock()
		return answerOut{}
	}
	what := w.Summary + " on " + w.Title
	if v.kind == answerYes {
		// Under the lock of the commit, the yes is timed again by the
		// highest threshold of every reading of the route so far: one that
		// came after it was judged, and raised T past it, makes it unsure,
		// never a send (Sol's eleventh review, finding 14).
		if why := lateYes(w, v); why != "" {
			again := *v
			again.kind, again.why = answerUnsure, why
			v = &again
		}
	}
	switch v.kind {
	case answerYes:
		// Under the lock of the commit: a route change after the yes was
		// judged drops it here (Sol's ninth review, finding 4).
		if !f.onRouteLocked(w) {
			n, line := f.routeDropLocked(w, routeChanged)
			f.mu.Unlock()
			f.note(n)
			return answerOut{tell: line}
		}
		f.proposed = nil
		err := f.commitLocked(w, 0, "Sami's yes: "+v.text)
		f.mu.Unlock()
		if err != nil {
			return answerOut{tell: "Program note: Sami said yes, but the voice is stopping, so the " + what + " was not sent. Tell him he can do it in Dispatch."}
		}
		return answerOut{tell: "Program note: Sami said yes, so the program is sending the " + what + " now. Say only that it is being sent; another program note tells when Dispatch has it.", committed: w.ID}
	case answerUnsure:
		fields := map[string]any{"act": w.ID, "text": v.text, "why": v.why, "prompt": prompt, "again_count": w.againCount}
		if w.againCount >= againMost {
			drop := "Sami's yes could still not be placed after the end of the line that asked him to say yes again, after " + strconv.Itoa(againMost) + " lines"
			n := f.dropLocked(w, drop, false)
			f.mu.Unlock()
			f.cfg.Audit.Write(w.Call, "proposal_yes_unsure", fields)
			f.note(n)
			return answerOut{tell: "Program note: the proposed " + what + " was dropped and nothing was sent: " + drop +
				". If Sami still wants it, make the call again: the program says its proposal itself."}
		}
		w.asking = true
		w.againCount++
		line := againLine(w.Kind)
		f.mu.Unlock()
		fields["again"] = line
		f.cfg.Audit.Write(w.Call, "proposal_yes_unsure", fields)
		return answerOut{again: line, tell: "Program note: Sami said yes, but the program could not tell that he began it after the proposal had played to its end, so nothing was sent yet. The program itself asks him now, in the words \"" + line +
			"\", to say yes again. Say nothing until he answers."}
	case answerOther:
		n := f.dropLocked(w, "Sami's answer was not a plain yes: "+quoted(cut(v.text, 200)), true)
		f.mu.Unlock()
		f.note(n)
		return answerOut{tell: "Program note: the proposed " + what + " was dropped and nothing was sent: Sami's answer was not a plain yes. Act on what he said; any write needs a new proposal."}
	}
	f.mu.Unlock()
	return answerOut{}
}

// lateYes is why plain yes v, judged against the last prompt of pending
// proposal w, does not begin at or after that prompt's audible end plus
// the highest threshold any reading of w's route gives with the prompt
// clip's echo (maxThreshold), with the word alignment the judge took; ""
// when it does. f.mu is held.
func lateYes(w *act, v *yesVerdict) string {
	t := maxThreshold(readingsOf(w.route, w.readings), v.echo).t + v.th.align
	if !v.late || v.start < w.end.hi.add(t) {
		return fmt.Sprintf("the yes began %d ms after the prompt's end, inside the %d ms threshold of the route's readings so far",
			v.start.sub(w.end.hi).Milliseconds(), t.Milliseconds())
	}
	return ""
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

// verdictOf is act id's review verdict (verdictApprove, verdictChanges),
// or "" for another write or no such act.
func (f *Functions) verdictOf(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w := f.findLocked(id); w != nil {
		return w.Verdict
	}
	return ""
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
	if f.mode != PostAtOnce && w.prompt > 0 {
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

// stripSentences is text without each run of its words (normWords) that
// is a proposal's sentence, nor a start of one that ends them (a speech
// still saying it). A run is cut from its first word to its last, and
// each place cut is left as " . ", so the rest keeps its own marks and its
// clauses stay apart (Sol's seventh review: the claim check took the words
// alone, and lost the marks its clauses are split at).
func stripSentences(text string, sentences [][]string) string {
	ws := normWords(text)
	gone := make([]bool, len(ws))
	for _, s := range sentences {
		if len(s) == 0 {
			continue
		}
		// The words not cut yet, in order: a run may span a place cut.
		var left []int
		for i := range ws {
			if !gone[i] {
				left = append(left, i)
			}
		}
		runAtLeft := func(k int, run []string) bool {
			for j, w := range run {
				if ws[left[k+j]].text != w {
					return false
				}
			}
			return true
		}
		for k := 0; k+len(s) <= len(left); {
			if runAtLeft(k, s) {
				for j := range s {
					gone[left[k+j]] = true
				}
				k += len(s)
				continue
			}
			k++
		}
		left = slices.DeleteFunc(left, func(i int) bool { return gone[i] })
		for k := min(len(s)-1, len(left)); k >= 2; k-- {
			if runAtLeft(len(left)-k, s[:k]) {
				for _, i := range left[len(left)-k:] {
					gone[i] = true
				}
				break
			}
		}
	}
	var b strings.Builder
	at := 0
	for i := 0; i < len(ws); i++ {
		if !gone[i] {
			continue
		}
		j := i
		for j+1 < len(ws) && gone[j+1] {
			j++
		}
		b.WriteString(text[at:ws[i].start])
		b.WriteString(" . ")
		at, i = ws[j].end, j
	}
	b.WriteString(text[at:])
	return b.String()
}

// PageUndo takes back, from the page's button, the pending proposal act
// (dropped, nothing sent) or a write still in its undo time (cancelled,
// with its undone note).
func (f *Functions) PageUndo(id string) (Pending, error) {
	f.mu.Lock()
	if w := f.proposed; w != nil && w.ID == id {
		n := f.dropLocked(w, "Sami pressed undo on the screen", true)
		p := w.view(StateCancelled)
		f.mu.Unlock()
		f.note(n)
		return p, nil
	}
	f.mu.Unlock()
	p, err := f.queue.Undo(id)
	if err != nil {
		return p, err
	}
	f.note(undoneNote(&p, "Sami pressed undo on the screen"))
	return p, nil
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
// the first one's title, and the title of the agent's session that wrote
// one of them, if known.
func (f *Functions) onTarget(key, session string) (title, agent string, asks []string) {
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
	for _, id := range asks {
		if a := f.snaps[id].Agent; a != "" {
			agent = a
			break
		}
	}
	return title, agent, asks
}

// alikeTarget reports whether a proposal to a target named by title would
// sound the same as one to another target read to the model: for a comment
// on issue key, an ask on another issue whose title sounds the same; for a
// message to session, whose agent works on agent, an ask that another
// session wrote whose title and agent sound the same. Such a proposal
// names its target by those words alone, so Sami could not tell by ear
// where it goes (found beside Sol's seventh review).
func (f *Functions) alikeTarget(key, session, title, agent string) bool {
	spoken := func(s string) []string {
		if s == "" {
			return nil
		}
		return wordsOf(spokenTitle(s))
	}
	t, a := spoken(title), spoken(agent)
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.snaps {
		s := f.snaps[id]
		if !slices.Equal(spoken(s.Title), t) {
			continue
		}
		if key != "" && !strings.EqualFold(s.IssueKey, key) ||
			key == "" && s.Session != "" && s.Session != session && slices.Equal(spoken(s.Agent), a) {
			return true
		}
	}
	return false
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
// none the write his words name, or his newest write in any state. His
// own words decide first (readUndo, the undo grammar): words with no undo
// verb take nothing back; words the grammar does not hold, or a name that
// fits no write or more than one (namedLocked), name no single write, and
// stop every write of the call not sent yet (stopUnsureLocked). A name
// takes the one write it fits, an older one too; with none, the write must
// be his newest that can be taken back (undoTargetLocked): the call's act
// alone is not trusted. A proposal is dropped at once; a write in its undo
// time is cancelled at once (by a plain undo, only the newest so waiting);
// a sent comment or message is taken back through a new proposal to delete
// or withdraw it, one at a time; anything else is refused, and an act that
// does not exist is never replaced by another. Arguments that cannot be
// read take nothing back.
func (f *Functions) undo(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Act string `json:"act"`
	}
	if err := decode(call, &args); err != nil {
		return undoLine(tools.StatusRefused, "", "Nothing was taken back: the arguments could not be read ("+cut(err.Error(), 200)+"). Give act as text, or leave it out for Sami's newest write.")
	}
	want := strings.ToLower(strings.TrimSpace(args.Act))
	key := "call " + call.ID
	if !call.HeardTo.IsZero() {
		key = "heard " + call.HeardTo.Format(time.RFC3339Nano)
	}
	now := time.Now()
	f.mu.Lock()
	for k, r := range f.undos {
		if now.Sub(r.at) > time.Hour {
			delete(f.undos, k)
		}
	}
	if r, spent := f.undos[key]; spent {
		f.mu.Unlock()
		why := "Nothing more was taken back: Sami's words already made one undo, and one request makes one undo."
		if r.line != "" {
			why += " " + strings.TrimPrefix(r.line, "Program note: ")
		}
		return undoLine(tools.StatusRefused, "", why+" Ask him which other write he wants taken back.")
	}
	f.undos[key] = undoRecord{at: now}
	read, words := readUndo(call.Heard)
	var named *act
	switch read {
	case undoNoAsk:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, "", "Nothing was taken back: Sami's words do not ask to take a write back ("+quoted(cut(call.Heard, 200))+"). Ask him what he wants.")
	case undoNamed:
		named = f.namedLocked(words)
	case undoPlain:
		// A word for the newest write that names a kind it is not ("that
		// comment" when the newest is an answer) speaks of some other
		// write: which one is not known.
		if w := f.newestLiveLocked(nil); w != nil && !undoKindFits(words, w.Kind) {
			read = undoUnsure
		}
	}
	if read == undoUnsure || (read == undoNamed && named == nil) {
		ref, _ := ctx.Value(callRefKey{}).(callRef)
		return f.stopUnsureLocked(ref.conv, call)
	}
	var w *act
	switch {
	case want != "":
		w = f.findLocked(want)
	case named != nil:
		w = named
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
		if why := f.undoTargetLocked(w, named); why != "" {
			f.mu.Unlock()
			return undoLine(tools.StatusRefused, w.ID, why)
		}
		n := f.dropLocked(w, "Sami took it back", true)
		f.mu.Unlock()
		f.note(n)
		return undoLine(tools.StatusOK, w.ID, "Dropped the proposed "+what+": nothing was sent.")
	case StateDropped:
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The proposed "+what+" was already dropped: nothing was sent.")
	case StateQueued:
		if named == nil && !f.newestQueuedLocked(w.ID) {
			f.mu.Unlock()
			return undoLine(tools.StatusRefused, w.ID, "Nothing was taken back: the "+what+" is not the newest write in its undo time, and an undo that names no write cancels only the newest. Sami can name it, or cancel it with its undo button on the screen.")
		}
		if why := f.undoTargetLocked(w, named); why != "" {
			f.mu.Unlock()
			return undoLine(tools.StatusRefused, w.ID, why)
		}
		p, err := f.queue.Undo(w.ID)
		f.mu.Unlock()
		if err != nil {
			return undoLine(tools.StatusRefused, w.ID, "Nothing was taken back: the "+what+" is being sent now.")
		}
		f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": w.ID, "kind": w.Kind, "ask": w.AskID, "title": w.Title, "by": "undo"})
		f.note(undoneNote(&p, "Sami took it back"))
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
	if why := f.backingLocked(w); why != "" {
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "Nothing was taken back: "+why)
	}
	if !takesBack(w.Kind) {
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, "The "+what+" already went out; Dispatch cannot take it back.")
	}
	if why := f.undoTargetLocked(w, named); why != "" {
		f.mu.Unlock()
		return undoLine(tools.StatusRefused, w.ID, why)
	}
	var back *act
	if w.Kind == "comment" {
		back = f.deletionLocked(w)
	} else {
		back = f.withdrawalLocked(w)
	}
	f.mu.Unlock()
	return f.propose(ctx, call, back)
}

// undoableLocked reports whether act w can still be taken back: a
// proposal, a write in its undo time, or a sent comment or message no
// take-back holds up (backingLocked). f.mu is held.
func (f *Functions) undoableLocked(w *act) bool {
	switch f.stateLocked(w) {
	case StateProposed, StateQueued:
		return true
	case StateSent:
		return takesBack(w.Kind) && f.backingLocked(w) == ""
	}
	return false
}

// undoTargetLocked is why the voice's undo call may not take back act w,
// or "" if it may, once Sami's words were read as an undo (readUndo) that
// names write named (nil for a plain undo, which names none). A write his
// words name is the one taken back, and the call must ask for it. A plain
// undo takes only his newest write that can be taken back
// (undoableLocked): "Undo that." never reaches past it (Sol's sixth and
// seventh reviews). f.mu is held.
func (f *Functions) undoTargetLocked(w, named *act) string {
	what := "the " + w.Summary + " on " + w.Title
	switch {
	case named != nil && named != w:
		return "Nothing was taken back: Sami's words name the " + named.Summary + " on " + named.Title + ", and the call asked to take back " + what + ". Ask him which one he wants taken back."
	case named == nil && f.newestLiveLocked(w) != w:
		return "Nothing was taken back: Sami's words name none of his writes, and " + what + " is not his newest write that can be taken back. Ask him which one he wants taken back."
	}
	return ""
}

// newestQueuedLocked reports whether act id is the newest write still in
// its undo time. f.mu is held.
func (f *Functions) newestQueuedLocked(id string) bool {
	items := f.queue.Items()
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].State == StateQueued {
			return items[i].Act == id
		}
	}
	return false
}

// deletionLocked is the proposal to delete sent comment w. f.mu is held.
func (f *Functions) deletionLocked(w *act) *act {
	d, made := f.cfg.Dispatch, w.Made
	del := &act{Kind: kindDelete, Target: w.ID, AskID: w.AskID, asks: slices.Clone(w.asks), Title: w.Title, Summary: "deletion of the comment",
		Issue: w.Issue, Text: w.Text, verbs: phrases("delete"),
		Sentence: endSentence("Delete the comment on " + spokenTitle(w.Title) + " that says: " + quoted(w.Text))}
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
// reply in its conversation. It is done only once the relay delivered it,
// as a message is: one Dispatch keeps for a session not running now, or
// whose delivery is not settled, has not reached the agent, so w is not
// taken back yet and its line says so (undelivered); one the relay could
// not deliver failed (errUndelivered), and frees w for another take-back.
// f.mu is held.
func (f *Functions) withdrawalLocked(w *act) *act {
	d, made, session, body := f.cfg.Dispatch, w.Made, w.Session, f.signed(withdrawText)
	wd := &act{Kind: kindWithdraw, Target: w.ID, asks: slices.Clone(w.asks), Title: w.Title, Summary: "withdrawal of the message",
		Session: w.Session, Text: withdrawText, agent: w.agent, verbs: phrases("withdraw"),
		Sentence: endSentence("Withdraw the message to the agent on " + spokenTitle(w.Title) + " that said: " + quoted(w.Text) + ", by telling it: " + quoted(withdrawText))}
	wd.send = func(ctx context.Context) error {
		sent, err := d.SendToAgent(ctx, session, body, "aside", made)
		if err != nil {
			return err
		}
		settled, delivered := "Dispatch took it; its delivery is not settled yet", false
		switch sent.State {
		case "failed":
			return undelivered("the withdrawal could not reach the session: " + cut(Plain(sent.Error), 200))
		case "queued":
			settled = "the session is not running now: it gets the withdrawal when it runs again"
		case "sent", "accepted":
			settled, delivered = "delivered to the session", true
		}
		f.mu.Lock()
		wd.Delivery, wd.undelivered = settled, !delivered
		w.TakenBack = delivered
		f.mu.Unlock()
		return nil
	}
	return wd
}
