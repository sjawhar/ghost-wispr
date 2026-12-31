package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	// this issue that was unsure, and Answer what the room said since.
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
	room     string // what it had said of the issue
	taken    bool   // an answer to it has let a call file: it is not open
	// times holds, by project, how often the room was sent the question about
	// it, this time included.
	times map[string]int
	// waits holds, by project and title, what the room had said when a call for
	// another issue was last told to wait for this question.
	waits map[[2]string]string
}

func (a *projectAsk) question() string { return "Do you mean the " + a.project + " project?" }

// projectQuestion is what the room said, for a review: room, or, once the room
// was asked which project it means, what it said before the question and since.
// The question holds in its exchange and in the next, which a room that let the
// first one end opens to answer.
func projectQuestion(asked *projectAsk, exchange int, room string) *ProjectQuestion {
	switch {
	case asked != nil && exchange == asked.exchange:
		return &ProjectQuestion{Room: asked.room, Asked: asked.question(), Answer: wordsSince(asked.heard, room)}
	case asked != nil && exchange == asked.exchange+1:
		return &ProjectQuestion{Room: asked.room, Asked: asked.question(), Answer: strings.TrimSpace(room)}
	}
	return &ProjectQuestion{Room: room}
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

// reviewProject has a separate model say whether the room named the project of
// c's filing, before c is admitted. Only a yes passes. A no is a refusal that
// has the voice ask which project; an unsure one has it ask whether the room
// means this one, and the next call for the issue is reviewed with that
// question and the room's answer. One call can take that answer. After
// maxProjectAsks questions the voice has the room say the key instead. The
// recorder's words can come after the call they led to, so with more of them
// the review is made once more; with words that came during that one too, a yes
// is unsure. So is the yes to words that have the key only inside a longer one.
// With no verdict nothing is filed; the vendor's error goes to the log alone,
// since the voice would tell the room a "no access" of the model as one of the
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
	s.mu.Lock()
	asked := s.asked[c.SessionID]
	if asked != nil && asked.taken {
		asked = nil
	}
	s.mu.Unlock()
	room := c.Heard
	for again := false; ; again = true {
		q := projectQuestion(asked, c.Exchange, room)
		q.Projects, q.Chosen, q.Title = keys, key, title
		verdict, err := s.actConfig.NamesProject(ctx, q)
		if err != nil {
			if ctx.Err() == nil {
				s.logError("voice: review the project of an issue", "", err)
			}
			return resultFromError("the project review", errors.New("nothing was filed: the model that checks whether the room named this project gave no answer"))
		}
		heard, unread := room, ""
		if c.HeardNow != nil {
			if now := c.HeardNow(); wordsSince(room, now) != "" {
				heard, unread = now, wordsSince(room, now)
			}
		}
		if unread != "" && !again {
			room = heard
			continue
		}
		judged := q.Room
		if q.Asked != "" {
			judged = q.Answer
		}
		var givenUp *projectAsk
		if verdict == ProjectNamed && q.Asked != "" && q.Answer != "" && asked.project != key && asked.title == title {
			givenUp = asked // the room wants this project instead
		}
		if verdict == ProjectNamed && (unread != "" || q.Asked != "" && q.Answer == "" || onlyInLongerWord(judged, key)) {
			// No review has read the last words, the room has not answered, or
			// it may have named something else.
			verdict = ProjectUnsure
		}
		switch verdict {
		case ProjectNamed:
			if q.Asked != "" && !s.takeAsked(c.SessionID, asked, c.Exchange) {
				return refusedResult("This call filed nothing: another call has already taken the room's answer to that question.")
			}
			return passes
		case ProjectNotNamed:
			return refusedResult("The room did not name that project. Ask the room which project they mean.")
		case ProjectUnsure:
			ask := &projectAsk{project: key, title: title, exchange: c.Exchange, heard: heard, room: strings.Join(strings.Fields(q.Room+" "+q.Answer+" "+unread), " "), waits: make(map[[2]string]string)}
			if first := s.openAsk(c.SessionID, ask, givenUp); first != ask {
				return refusedResult("The " + key + " issue was not filed: the room is asked about one project at a time, and first about " + first.project + ". This call adds no question. When they have answered, call file_issue again for the " + first.project + " issue, and then for the " + key + " issue.")
			}
			if ask.times[key] > maxProjectAsks {
				return refusedResult("Nothing was filed: the room was asked about the " + key + " project and it is still not clear. Do not ask that again. Tell the room that nothing was filed, and that saying the project's key, " + key + ", files the issue there. When they say it, call file_issue again with " + key + ".")
			}
			return refusedResult("Nothing was filed: it is not clear that the room means the " + key + " project. Ask the room only this: " + ask.question() + " If they say yes, call file_issue again with " + key + ".")
		default:
			return errorResult(errors.New("nothing was filed: the check whether the room named this project gave no verdict"))
		}
	}
}

// openAsk makes ask the open question of session and returns it, or returns the
// open one about another project, which the room answers first: with two
// questions open, its yes would have two meanings. The other issue waits until
// the room has said something since it was told to: the words between two calls
// can be the end of the request that led to both. It does not wait for a
// question that has come maxProjectAsks times, nor for givenUp.
//
// Only a call for a project sends the question about it, and openAsk counts
// each here, whatever was asked or filed in between. A second call before the
// room has spoken is the same question. The counts hold for the exchange, and
// go on in the next one with a question that is still open.
func (s *Set) openAsk(session string, ask, givenUp *projectAsk) *projectAsk {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.asked[session]
	open := last != nil && !last.taken
	if last != nil && (ask.exchange <= last.exchange || open && ask.exchange == last.exchange+1) {
		ask.times = maps.Clone(last.times)
	} else {
		ask.times = make(map[string]int)
	}
	if open && last.project != ask.project && last.exchange == ask.exchange && last.times[last.project] <= maxProjectAsks && last != givenUp {
		issue := [2]string{ask.project, ask.title}
		if told, waits := last.waits[issue]; !waits || wordsSince(told, ask.heard) == "" {
			last.waits[issue] = ask.heard
			return last
		}
	}
	if !open || last.project != ask.project || last.exchange != ask.exchange || wordsSince(last.heard, ask.heard) != "" {
		ask.times[ask.project]++
	}
	s.asked[session] = ask
	return ask
}

// takeAsked spends asked, a question of session that the room has answered. It
// is false when another call has spent it: an answer files once, also when two
// calls are reviewed on it at the same time. Of asked only the counts stay, for
// the rest of exchange. A question that session has been sent to ask since then
// stays whole.
func (s *Set) takeAsked(session string, asked *projectAsk, exchange int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if asked.taken {
		return false
	}
	asked.taken = true
	if s.asked[session] == asked {
		s.asked[session] = &projectAsk{exchange: exchange, taken: true, times: asked.times}
	}
	return true
}

// onlyInLongerWord reports whether said has key only as the start of a longer
// word. "The Smokehouse project" can be a project that Dispatch does not have,
// and the review takes a longer form of a key for the key. A hyphen joins a
// word ("zlib-ng"); an apostrophe ends it ("Smoke's").
func onlyInLongerWord(said, key string) bool {
	const hyphens = "-_\u2010\u2011"
	key = strings.ToLower(key)
	longer := false
	for _, word := range strings.FieldsFunc(strings.ToLower(said), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune(hyphens, r)
	}) {
		word = strings.Trim(word, hyphens)
		if word == key {
			return false
		}
		longer = longer || strings.HasPrefix(word, key)
	}
	return longer
}
