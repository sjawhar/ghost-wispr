package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// projectReviewTimeout bounds one review: a filing the room waits for.
const projectReviewTimeout = 15 * time.Second

// ProjectQuestion is a filing the voice is about to make, for a separate model
// to review: did the room say that it goes in this project?
type ProjectQuestion struct {
	// Room is what the room said in the exchange, from the wake word on, and
	// up to the question in Asked when there is one.
	Room string `json:"room"`
	// Asked is the question the unit sent the voice to ask, after a review of
	// this issue that was unsure, and Answer what the room said since. Where
	// only the project's key counts, Asked is keyQuestion.
	Asked  string `json:"asked,omitempty"`
	Answer string `json:"answer,omitempty"`
	// Projects are Dispatch's current project keys.
	Projects []string `json:"projects"`
	Chosen   string   `json:"chosen"`
	Title    string   `json:"title"`
}

// ProjectVerdict is a review's answer.
type ProjectVerdict string

const (
	// ProjectNamed says that the room named the project as the place to file.
	ProjectNamed ProjectVerdict = "yes"
	// ProjectNotNamed says that nothing the room said names it.
	ProjectNotNamed ProjectVerdict = "no"
	// ProjectUnsure says that the room used a word like its key, but perhaps
	// not to say where to file.
	ProjectUnsure ProjectVerdict = "unsure"
)

// projectReviewPrompt states what naming a project is, not the phrases that a
// voice got wrong. It gives its examples in words that are no project's key.
const projectReviewPrompt = `You check one thing before a meeting's voice assistant files an issue: did the room say that the issue goes in the project the assistant chose? You get, as data, what the room said as a speech recognizer wrote it, the keys of all projects, the key the assistant chose, and the title the assistant wrote. An issue filed in a project that the room did not name is worse than one more question to the room.

Look for the words with which the room, in asking for the issue, said where to file it. With the key GARDEN they are
- a place for the issue: "file an issue in garden: ...", "for the garden project", "in Garden's project", "in the garden team's project", "log it under garden", "put it on the garden board", "add a bug to garden";
- the kind of issue it asks for: "open a garden ticket", "log a garden issue called ...", "garden bug, title ...", "make that a garden issue". This is not a problem that the room tells of, such as "we ran into a garden issue";
- an answer to the question which project, as a short last sentence: "Garden.", "The garden one."
Another form of the key counts as the key: longer, shorter, plural, or spelled as it sounds, such as "gardening", "gard" or "g r d n" for GRDN. A word that fits another project's key better names that project.

Take the whole name of the place. It ends at a colon, a comma, "called" or "the title is", and when it holds more than the key and a word such as "project" or "board", it is the name of something else that only has the key in it. What comes after such a mark is the title. The recognizer can drop the mark; then the title follows the place at once, and you find where it starts from the room's words, by which reading makes a sensible place and a sensible title. The assistant wrote its title after it chose the project, and can have left out a word that it took for the project, so its title proves nothing.

The verdict is
- "yes" only when those words say where to file and name the chosen project and nothing else, so that a careful listener has no doubt;
- "unsure" when a word like the key is in what the room said, but not clearly as the place to file: it describes the problem or says what the issue is about, it is in the title, it is part of a longer name or of the name of a person, a place, a team, a meeting or a thing, or the words can be read in two ways;
- "no" when the room named another project or place, or said nothing like the key.

Put into evidence the room's own words that you judged by, or nothing. Put into kind what those words name: "project" when they say only where to file, else "problem", "title", "person", "place", "thing", "team", "meeting", "subject" or "none". Then give the verdict.`

// projectAnswerPrompt follows projectReviewPrompt when the room was asked.
const projectAnswerPrompt = `

The assistant has since asked the room the question in asked, and answer is what the room said after it. Judge by the answer, not by what the room said before. People in the room also talk to each other: when what follows a "yes" is about something else, that yes was for a person and not for the assistant. The verdict on the chosen project is
- "yes" when the answer says yes to a question about the chosen project, or says to file in the chosen project, also after a no to another one: with GARDEN chosen, "yes", "that one", "no, garden", "put it in garden"; kind is then "project";
- "no" when the answer declines the chosen project or names another one;
- "unsure" when it does neither clearly, or was not meant for the assistant.
A question that the room asks back, instead of an answer, is not a yes, also when one could take it to agree: the room has not decided.`

// ReviewProject asks client whether the room named the project q's filing
// chose. An answer it cannot read is an error, never a verdict.
func ReviewProject(ctx context.Context, client llm.Client, q *ProjectQuestion) (ProjectVerdict, error) {
	ctx, cancel := context.WithTimeout(ctx, projectReviewTimeout)
	defer cancel()
	question, err := json.Marshal(q)
	if err != nil {
		return "", fmt.Errorf("the project review's question: %w", err)
	}
	prompt := projectReviewPrompt
	if q.Asked != "" {
		prompt += projectAnswerPrompt
	}
	// The model writes the room's words, then what they name, and only then its
	// verdict: the properties go out in the order of their names.
	raw, err := client.CompleteJSON(ctx, []llm.Message{{Role: "system", Content: prompt}, {Role: "user", Content: string(question)}},
		llm.JSONSchema(map[string]string{"evidence": "string", "kind": "string", "verdict": "string"}))
	if err != nil {
		return "", err
	}
	var answer struct{ Kind, Verdict string }
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("the project review's answer: %w", err)
	}
	switch verdict := ProjectVerdict(strings.ToLower(strings.TrimSpace(answer.Verdict))); verdict {
	case ProjectNamed:
		if answer.Kind != "project" {
			return ProjectUnsure, nil
		}
		return ProjectNamed, nil
	case ProjectNotNamed, ProjectUnsure:
		return verdict, nil
	default:
		return "", errors.New("the project review's answer has no verdict")
	}
}

// maxProjectAsks is how often the room gets the question about one project in
// an exchange.
const maxProjectAsks = 2

// projectAsk is the question the voice was last sent to ask the room in a
// recorder session: whether it means project.
type projectAsk struct {
	project  string
	title    string
	exchange int
	heard    string // what the room had said in that exchange
	spoken   bool   // heard has words that the room said after the question came
	// heardNow is HeardNow of the call that it came to: heard, and what the
	// room said after it in that exchange. nil: nothing.
	heardNow func() string
	room     string // what it had said of the issue
	// taken is set once an answer has let a call file: the question is not open.
	// The same question sent again shares it.
	taken *bool
	// times holds, by project, how often the room was sent the question about
	// it, this time included.
	times map[string]int
	// waits holds, by project and title, what the room had said when a call for
	// another issue was last told to wait for this question.
	waits map[[2]string]string
	// byKey marks a wish for the project's key: no yes answers it. A late one
	// came to the voice when a later exchange had opened.
	byKey, late bool
	// keys holds, by project, the last wish for the key of another issue's
	// project that came while this question was open.
	keys map[string]*projectAsk
	next *projectAsk // what the voice was told to ask after it, about any project
}

func (a *projectAsk) question() string { return "Do you mean the " + a.project + " project?" }

// before is what the room said after a in a's own exchange, for a call of a
// later one. It is "no" once that is forgotten, as after a pause, since a no can
// have been in it.
func (a *projectAsk) before(exchange int) string {
	if exchange == a.exchange || a.heardNow == nil {
		return ""
	}
	now := a.heardNow()
	if now == "" {
		return "no"
	}
	return wordsSince(a.heard, now)
}

// keyQuestion is what the room was last asked where only a project's key
// counts. A review that gets the yes-or-no question there takes a yes to
// something else for the room's yes.
const keyQuestion = "Which project does the issue go in? Say the project's key."

// add puts b after all that the voice was told to ask since a.
func (a *projectAsk) add(b *projectAsk) {
	for a.next != nil {
		a = a.next
	}
	a.next = b
}

// since is what the room has said since a, when heard is what it has said in
// exchange.
func (a *projectAsk) since(exchange int, heard string) string {
	switch {
	case exchange == a.exchange:
		return wordsSince(a.heard, heard)
	case exchange > a.exchange:
		return strings.TrimSpace(heard)
	}
	return ""
}

// projectQuestion is what the room said, for a review: room, or, once the room
// was asked which project it means, what it said before the question and since.
// The question holds in its exchange and in the next, which a room that let the
// first one end opens to answer.
func projectQuestion(asked *projectAsk, exchange int, room string) *ProjectQuestion {
	if asked == nil || exchange != asked.exchange && exchange != asked.exchange+1 {
		return &ProjectQuestion{Room: room}
	}
	return &ProjectQuestion{Room: asked.room, Asked: asked.question(), Answer: asked.since(exchange, room)}
}

// wordsSince is what now, a later text of the same speech, says after the words
// of before. The recorder can rewrite capitals and points as it goes on, and
// from a word that it changed on, all of now counts as new.
func wordsSince(before, now string) string {
	bare := func(word string) string {
		return strings.ToLower(strings.TrimFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }))
	}
	old, words := strings.Fields(before), strings.Fields(now)
	n := 0
	for n < len(old) && n < len(words) && bare(old[n]) == bare(words[n]) {
		n++
	}
	return strings.Join(words[n:], " ")
}

// reviewProject has a separate model say whether the room named the project
// of c's filing, before c is admitted. Only a yes passes. A no is a refusal
// that has the voice ask which project; an unsure one has it ask whether the
// room means this one, and the next call for the issue is reviewed with that
// question and the room's answer. One call can take that answer. After
// maxProjectAsks questions, or while one about another project is open, the
// voice has the room say the key instead. The recorder's words can come
// after the call they led to, so with more of them the review is made once
// more; with words that came during that one too, a yes is unsure. So is the
// yes to words that have the key only inside a longer one, or that can name
// another project whose key starts with this one (eitherKey), and to an answer
// without the key of a project that the question was not about. With no verdict
// nothing is filed; the vendor's error goes to the log alone, since the
// voice would tell the room a "no access" of the model as one of the
// project. A call admitAct refuses anyway passes.
func (s *Set) reviewProject(ctx context.Context, c *Call) Result {
	passes := Result{Status: StatusOK}
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return passes
	}
	title := strings.TrimSpace(args.Title)
	key, keys, found := s.projectOf(args.Project)
	if !found || strings.TrimSpace(key) == "" || title == "" {
		return passes
	}
	if s.actConfig.NamesProject == nil {
		return errorResult(errors.New("nothing was filed: no model is set to check that the room named this project"))
	}
	issue := issueOf(c.SessionID, key, title)
	if told, filed := s.filedAlready(ctx, c, issue, false); filed {
		return told
	}
	asked := s.askedAbout(c.SessionID, key, title)
	room := c.Heard
	if c.ReviewTurns != nil {
		room = ""
		if n := len(c.ReviewTurns); n > 0 {
			room = c.ReviewTurns[n-1]
		}
	}
	for again := false; ; again = true {
		q := projectQuestion(asked, c.Exchange, room)
		if turns := c.ReviewTurns; turns != nil {
			if q.Answer != "" && len(turns) > 0 {
				turns = turns[:len(turns)-1]
			}
			q.Room = strings.Join(turns, "\n")
		}
		q.Projects, q.Chosen, q.Title = keys, key, title
		if q.Answer != "" && asked.project == key {
			if yes, _ := s.oneMeaning(asked, key, q.Answer, c.Exchange, room); !yes {
				q.Asked = keyQuestion
			}
		}
		if ctx.Err() != nil {
			return Result{Status: StatusCancelled}
		}
		verdict, err := s.actConfig.NamesProject(ctx, q)
		if ctx.Err() != nil {
			return Result{Status: StatusCancelled}
		}
		if err != nil {
			if ctx.Err() == nil {
				s.logError("voice: review the project of an issue", "", err)
			}
			return resultFromError("the project review", errors.New("nothing was filed: the model that checks whether the room named this project gave no answer"))
		}
		if verdict == ProjectNamed {
			// This can wait for a call that files the issue now, so what the
			// room has said is read after it.
			if told, filed := s.filedAlready(ctx, c, issue, true); filed {
				return told
			}
		}
		heard, unread := room, ""
		if c.HeardNow != nil {
			if now := c.HeardNow(); wordsSince(room, now) != "" {
				heard, unread = now, wordsSince(room, now)
			}
		}
		after, later := "", false
		if c.HeardLater != nil {
			after, later = c.HeardLater()
		}
		if unread != "" && !again {
			s.dropFiling(c) // another call can file the issue meanwhile
			room = heard
			continue
		}
		judged, before := q.Room, ""
		if q.Asked != "" {
			judged, before = q.Answer, asked.before(c.Exchange)
		}
		var givenUp *projectAsk
		if verdict == ProjectNamed && q.Asked != "" && q.Answer != "" && asked.project != key {
			givenUp = asked // the room wants this project instead, for the same issue
		}
		_, onlyLonger := keyIn(judged, key)
		projectWords := judged
		// An explicit key in the latest turn can settle an earlier mention
		// of a similar key when the reviewer confirms the order.
		if c.ReviewTurns != nil && q.Asked == "" {
			if whole, _ := keyIn(room, key); whole {
				projectWords = room
			}
		}
		oneMeaning := true
		if q.Asked != "" {
			yes, said := s.oneMeaning(asked, key, q.Answer, c.Exchange, room)
			oneMeaning = yes || said
		}
		if verdict == ProjectNamed && (unread != "" || onlyLonger || eitherKey(projectWords, key, keys) || !oneMeaning) {
			// No review has read the last words, the room may have named
			// something else, or its answer may be to something else.
			verdict = ProjectUnsure
		}
		// No review has read what came in a later exchange, so a "no" there
		// stops this call whatever it is about.
		if _, no := afterNo(lowerWords(after)); verdict == ProjectNamed && (no || s.hasAsked(c.SessionID) && turnedDown(before+" "+judged, key)) {
			verdict = ProjectNotNamed
		}
		switch verdict {
		case ProjectNamed:
			if q.Asked != "" && !s.takeAsked(ctx, c.SessionID, asked, title, c.Exchange, room) {
				return refusedResult("This call filed nothing: another call has already taken the room's answer to that question.")
			}
			return passes
		case ProjectNotNamed:
			s.markAsked(ctx, c.SessionID, c.Exchange)
			return refusedResult("The room did not name that project. Ask the room which project they mean.")
		case ProjectUnsure:
			ask := &projectAsk{project: key, title: title, exchange: c.Exchange, heard: heard, heardNow: c.HeardNow, room: strings.Join(strings.Fields(q.Room+" "+q.Answer+" "+unread), " "), waits: make(map[[2]string]string), keys: make(map[string]*projectAsk)}
			first, byKey := s.openAsk(ctx, c.SessionID, ask, givenUp, later)
			if first == nil {
				return Result{Status: StatusCancelled}
			}
			if byKey {
				why := "it is not clear that the room means the " + key + " project. Do not ask for a yes: it could be the answer to another question."
				if first == ask {
					why = "the room was asked about the " + key + " project and it is still not clear. Do not ask that again."
				}
				return refusedResult("Nothing was filed: " + why + " Tell the room that nothing was filed, and that saying the project's key, " + key + ", files the issue there. When they say it, call file_issue again with " + key + ".")
			}
			if first != ask {
				return refusedResult("The " + key + " issue was not filed: the room is asked about one project at a time, and first about " + first.project + ". This call adds no question. When they have answered, call file_issue again for the " + first.project + " issue, and then for the " + key + " issue.")
			}
			return refusedResult("Nothing was filed: it is not clear that the room means the " + key + " project. Ask the room only this: " + ask.question() + " If they say yes, call file_issue again with " + key + ".")
		default:
			return errorResult(errors.New("nothing was filed: the check whether the room named this project gave no verdict"))
		}
	}
}

// askedAbout is what the room was asked in session that a call for title in
// project is reviewed with. That is the open question when it is about this
// project or this issue. An answer to it says nothing of another issue's
// project: "no, the other one" names none. So another issue is reviewed on the
// room's words alone, or, once the room was told that its key files it, with that.
func (s *Set) askedAbout(session, project, title string) *projectAsk {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	asked := s.asked[session]
	if asked != nil && asked.project != project && asked.title != title {
		asked = asked.keys[project]
	}
	if asked == nil || *asked.taken {
		return nil
	}
	return asked
}

// openAsk makes ask the open question of session and returns it. While a
// question about another project is open, a yes would have two meanings, so ask
// gets none: openAsk returns the open one, and its issue waits. Once the room has
// said something since the issue was told to wait, only the key files it
// (byKey), since those words can also be the end of the request that led to
// both calls. It does not wait for a question that has come maxProjectAsks times
// or is left from the exchange before. The question givenUp is not open.
//
// A call of an exchange that a later one has followed (later), also one that has
// ended, gets no question either: the room can have said the yes before it came.
//
// Only a call for a project sends the question about it, and openAsk counts
// each here, whatever was asked or filed in between; past maxProjectAsks it is
// byKey too. A second call before the room has spoken is the same question. The
// counts hold for the exchange, and go on in the next one with a question that is
// still open.
func (s *Set) openAsk(ctx context.Context, session string, ask, givenUp *projectAsk, later bool) (first *projectAsk, byKey bool) {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	if ctx.Err() != nil {
		return nil, false
	}
	last := s.asked[session]
	open := last != nil && !*last.taken
	if later || last != nil && ask.exchange < last.exchange {
		ask.byKey, ask.late = true, true
		if last == nil {
			last = noQuestion(ask.exchange)
			s.asked[session] = last
		}
		last.add(ask)
		return last, true
	}
	if open && last.project != ask.project && last != givenUp && ask.exchange <= last.exchange+1 {
		issue := [2]string{ask.project, ask.title}
		if told, waits := last.waits[issue]; last.exchange == ask.exchange && last.times[last.project] <= maxProjectAsks && (!waits || wordsSince(told, ask.heard) == "") {
			last.waits[issue] = ask.heard
			return last, false
		}
		ask.byKey, ask.taken = true, new(bool)
		last.keys[ask.project] = ask
		last.add(ask)
		return last, true
	}
	ask.times = make(map[string]int)
	if last != nil && (ask.exchange == last.exchange || open && ask.exchange == last.exchange+1) {
		ask.times = maps.Clone(last.times)
	}
	if !open || last.project != ask.project || last.exchange != ask.exchange || last.spoken || wordsSince(last.heard, ask.heard) != "" {
		ask.times[ask.project]++
	}
	ask.byKey, ask.taken = ask.times[ask.project] > maxProjectAsks, new(bool)
	if open && last.project == ask.project {
		ask.taken, ask.keys = last.taken, last.keys
	}
	if last != nil {
		last.add(ask)
	}
	s.asked[session] = ask
	return ask, ask.byKey
}

// oneMeaning reports why answer, what the room said after asked, can only be
// for key's project: a yes in it is to the question about that project (yes),
// or it has the key (said). When the voice was told to ask something about
// another project after that, and the room has spoken since, a yes can be to
// that, and only the key in those words counts. After a late one nothing
// counts, until the voice was told to ask about this project again. room is
// what the call, of exchange, has read.
func (s *Set) oneMeaning(asked *projectAsk, key, answer string, exchange int, room string) (yes, said bool) {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	yes = answer != "" && asked.project == key && !asked.byKey
	for n := asked.next; n != nil; n = n.next {
		switch {
		case n.project == asked.project:
		case n.late:
			return false, false // which of the room's words came after it is not known
		default:
			if words := n.since(exchange, room); words != "" {
				yes = false
				if len(words) < len(answer) {
					answer = words
				}
			}
		}
	}
	said, _ = keyIn(answer, key)
	return yes, said
}

// takeAsked spends asked, a question of session that the room has answered. It
// is false when another call has spent it, or the same question sent again: an
// answer files once, also when two calls are reviewed on it at the same time. Of
// the question only the counts stay, for the rest of exchange. A question about
// another project that session has been sent to ask since then stays whole. So
// does this one when it was sent again since: the voice can still ask it. What
// this call has read, room, is no answer to it, and if it was for title too, which
// files now, no yes is.
func (s *Set) takeAsked(ctx context.Context, session string, asked *projectAsk, title string, exchange int, room string) bool {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	if ctx.Err() != nil || *asked.taken {
		return false
	}
	*asked.taken = true
	last := s.asked[session]
	switch {
	case last.taken != asked.taken:
	case last != asked:
		again := *last // in its place among what was asked since
		again.taken, again.byKey = new(bool), last.byKey || last.title == title
		if last.since(exchange, room) != "" {
			again.exchange, again.heard, again.spoken = exchange, room, true
		}
		last.next, s.asked[session] = &again, &again
	default:
		counts := &projectAsk{exchange: max(exchange, last.exchange), taken: last.taken, times: last.times}
		s.asked[session] = counts
	}
	return true
}

// noQuestion stands for what the room was asked in exchange that no yes answers.
func noQuestion(exchange int) *projectAsk {
	taken := true
	return &projectAsk{exchange: exchange, taken: &taken, times: make(map[string]int)}
}

// markAsked records that the voice was sent to ask the room, in exchange of
// session, which project an issue goes in (hasAsked).
func (s *Set) markAsked(ctx context.Context, session string, exchange int) {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	if ctx.Err() == nil && s.asked[session] == nil {
		s.asked[session] = noQuestion(exchange)
	}
}

// hasAsked reports whether the voice was ever sent to ask the room about a
// project in session: an answer can come some exchanges later.
func (s *Set) hasAsked(session string) bool {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	return s.asked[session] != nil
}

// turnedDown reports whether said, what the room said of key's project or after,
// has a "no" and not the key after the last one. "Garden. No, docs." turns
// GARDEN down. The review can take the key before the no for the answer, and a
// call that is out since before the no has read nothing of it.
func turnedDown(said, key string) bool {
	rest, no := afterNo(lowerWords(said))
	return no && !slices.Contains(rest, strings.ToLower(key))
}

// afterNo is words after the last "no", if there is one.
func afterNo(words []string) (rest []string, no bool) {
	for i := len(words) - 1; i >= 0; i-- {
		if words[i] == "no" {
			return words[i+1:], true
		}
	}
	return words, false
}

// keyIn reports whether said has key as a word, and whether it has key only as
// the start of a longer one. "The Smokehouse project" can be a project that
// Dispatch does not have, and the review takes a longer form of a key for the
// key. A hyphen joins a word ("zlib-ng"); an apostrophe ends it ("Smoke's").
func keyIn(said, key string) (whole, onlyLonger bool) {
	key = strings.ToLower(key)
	for _, word := range lowerWords(said) {
		if word == key {
			return true, false
		}
		onlyLonger = onlyLonger || strings.HasPrefix(word, key)
	}
	return false, onlyLonger
}

func lowerWords(said string) []string {
	const hyphens = "-_\u2010\u2011"
	words := strings.FieldsFunc(strings.ToLower(said), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune(hyphens, r)
	})
	for i := range words {
		words[i] = strings.Trim(words[i], hyphens)
	}
	return words
}

// eitherKey reports whether said can name key's project and another one whose
// key starts with it, or the other way round: it has the shorter key as a word,
// and a longer form of it that is or starts the longer key. With GARDEN and
// GARDENS, "The garden is cold. Gardens." names neither for sure. "Garden. Hmm,
// no, gardens." does: of a correction only the words after the no count.
func eitherKey(said, key string, keys []string) bool {
	words := lowerWords(said)
	if rest, no := afterNo(words); no && slices.Contains(rest, strings.ToLower(key)) {
		words = rest
	}
	for _, other := range keys {
		short, long := strings.ToLower(key), strings.ToLower(other)
		if len(short) > len(long) {
			short, long = long, short
		}
		if short != long && strings.HasPrefix(long, short) && slices.Contains(words, short) && slices.ContainsFunc(words, func(word string) bool {
			return word != short && strings.HasPrefix(word, short) && strings.HasPrefix(long, word)
		}) {
			return true
		}
	}
	return false
}
