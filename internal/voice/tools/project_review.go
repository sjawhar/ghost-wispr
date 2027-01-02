package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// projectReviewTimeout bounds one review: a filing the room waits for.
const projectReviewTimeout = 15 * time.Second

// ProjectQuestion is a filing the voice is about to make, for a separate model
// to review: at the end of the conversation, does the room want this issue filed
// in the project the voice chose? The fields go out in this order.
type ProjectQuestion struct {
	// Conversation is what was said in the meeting, in order, from the exchange
	// before the call's, or from that of the first call for the same title when
	// it came earlier.
	Conversation []Said `json:"conversation"`
	// Projects are Dispatch's current project keys.
	Projects []string `json:"projects"`
	Chosen   string   `json:"chosen"`
	Title    string   `json:"title"`
	// Filed is, for the request check alone, the titles of the issues filed
	// already in the chosen project from this conversation (filedInLocked).
	// The review never gets it, so its question is as it was.
	Filed []string `json:"filed,omitempty"`
}

// Said is one line of a ProjectQuestion's conversation.
type Said struct {
	Exchange int `json:"exchange"`
	// Speaker is "room", "assistant" for the voice, or "room or assistant" for
	// words that came from the room while they were mostly the voice's own.
	Speaker string `json:"speaker"`
	Words   string `json:"words"`
}

// ProjectVerdict is a review's answer.
type ProjectVerdict string

const (
	// ProjectNamed says that the room wants the issue in the project.
	ProjectNamed ProjectVerdict = "yes"
	// ProjectNotNamed says that nothing the room said names the project, or
	// that it named another one.
	ProjectNotNamed ProjectVerdict = "no"
	// ProjectUnsure says that the room used a word like its key, but perhaps
	// not to say where to file, or did not answer clearly.
	ProjectUnsure ProjectVerdict = "unsure"
	// ProjectRefused is a no of the kind "refused": the room declined the
	// project or the issue, or took the request back.
	ProjectRefused ProjectVerdict = "refused"
	// ProjectUnasked is a no of the kind "unasked": the room did not ask for
	// this issue.
	ProjectUnasked ProjectVerdict = "unasked"
)

// projectReviewPrompt states what naming a project and turning it down are, not
// the phrases that a voice got wrong. It gives its examples in words that are no
// project's key.
const projectReviewPrompt = `You check one thing before a meeting's voice assistant files an issue: at the end of this conversation, does the room want this issue filed in the project the assistant chose? You get, as data, the conversation so far in the order it was said, the keys of all projects, the key the assistant chose, and the title the assistant wrote. Each line has its exchange, its speaker and its words. An exchange starts when someone calls the assistant; a later exchange is some seconds to minutes later. The speaker is "room" for the people in the meeting, whose words a speech recognizer wrote; "assistant" for what the assistant said; and "room or assistant" for words heard while the assistant spoke or just after, which can be the room or the assistant's own voice heard back. The room calls the assistant by its name, which the recognizer can write as "Wispr", "Whisper" or the like; such a name at the start of what the room says means that what follows is meant for the assistant. Only the room's words can say where to file; the assistant's own words never do. An issue filed in a project that the room did not name or confirm is worse than one more question to the room, and an issue filed after the room turned it down is worse still.

Look for the words with which the room, in asking for the issue, said where to file it. With the key GARDEN they are
- a place for the issue: "file an issue in garden: ...", "for the garden project", "in Garden's project", "in the garden team's project", "log it under garden", "put it on the garden board", "add a bug to garden";
- the kind of issue it asks for: "open a garden ticket", "log a garden issue called ...", "garden bug, title ...", "make that a garden issue". This is not a problem that the room tells of, such as "we ran into a garden issue";
- an answer to the question which project, as a short last sentence: "Garden.", "The garden one."
The key also counts when the room says the word that the key is short for, another form of that same word, or the key split or spelled out, such as "gardens", "gardening" or "g r d n" for GRDN, or "marketing" for MKTG. Any other name is another name, also when it begins with the key's letters or sounds like the key: a word with a meaning of its own, such as a place, a person, a thing or a product, that only shares the key's first letters or its sound, such as "Gardenia", "Gardena" or "Gordon" for GARDEN. Such a name never names the key, in a request or in an answer, and it is not a no either: the recognizer can write the key as such a name, so only the room can tell which it meant, and the verdict is "unsure". A word that fits another project's key better names that project.

Take the whole name of the place. It ends at a colon, a comma, "called" or "the title is", and when it holds more than the key and a word such as "project" or "board", it is the name of something else that only has the key in it. What comes after such a mark is the title. The recognizer can drop the mark; then the title follows the place at once, and you find where it starts from the room's words, by which reading makes a sensible place and a sensible title. The assistant wrote its title after it chose the project, and can have left out a word that it took for the project, so its title proves nothing about where to file; it only tells what the issue is about.

The room can also say where to file in answer to the assistant, as to "Do you mean the GARDEN project?". A yes to that question names the project it was about, for the issue it was about, and nothing else; when the assistant asked two different questions before it, a yes alone does not tell which one it answers. An answer that names a project names that one, also after a no to another: with GARDEN chosen, "yes" or "that one" to the question about GARDEN, or "no, garden" or "put it in garden" to a question about another project. People in the room also talk to each other: when what comes with a yes is about something else, that yes was for a person and not for the assistant. A question that the room asks back, instead of an answer, is not a yes, also when one could take it to agree: the room has not decided. Once the assistant has asked the room about a project for this issue, the room's answer decides: only a yes to that question or a project that the room names after it can confirm a project, and what the room said before the question does not, since the assistant asked because it was not clear.

Read the whole conversation to its last line, and judge what the room wants at its end. At any point the room can decline the chosen project or the issue, take back what it asked for, put it off, overrule it, or name another project or place, and it does so in many ways, most of them without the word no. Words that give a reason not to file the issue, or show that the room no longer wants it, turn it down also when they ask for nothing. Several people speak as the room: when one agrees and another objects, the room has not agreed. Judge by what the room's words mean in the conversation, not by single words: a yes said in irony, or with words that speak against filing, is not a yes. Once the room has turned the chosen project or the issue down, later words count for it only when they clearly ask again for this issue in the chosen project, by naming the project again: a yes alone does not, since it can answer an earlier question or something else. When you cannot tell whether words turned it down, the room has not clearly agreed, also if a yes follows them. Words from "room or assistant" can show that the room turned the project or the issue down, but they never name a project or say yes by themselves. After the room has clearly named the chosen project or said yes to it, words that are not about this issue take nothing back: thanks and other polite words, words that say the room has nothing more for the assistant, talk about other things, or a no or a stop that answers something else.

The conversation can be about more than one issue. Judge only the one with this title: a request that tells of another problem is another issue, and a request, a project named, a yes or a no that was about another issue says nothing about this one, also when it is the same project; a yes that could be for either is not clear.

The room must also have asked for this issue. Whatever the room says to the assistant about an issue that it wants asks for it: asking to file, log or track something, giving the issue's title or its project, or only telling the assistant of a bug, a problem or a task; a new issue that is to follow up, refer to or be linked to another one is asked for too. The assistant writes titles in its own words and short, so a title that tells of what the room asked about, in other words, is asked for. The room did not ask for this issue when its title is about something that the room never put to the assistant as an issue: a task that the room gives to one of its people instead, a yes or other words said to a person, talk among the people in the room, something the room asked the assistant to do that is not filing a new issue, such as answering a question, taking notes, a reminder, a summary, or only a comment on, a change to or a look at an issue that exists, or a second title beside the one the room asked for, also when it is about the same thing but tells of another problem or task. A project named or confirmed for another issue does not ask for this one.

The verdict is
- "yes" only when the room asked for an issue about what this title says and said where to file, in its request or, once the assistant asked, in its answer, and named the chosen project and nothing else, so that a careful listener has no doubt, and nothing the room said after that turns it down;
- "no" when the room declined the chosen project or the issue, took it back, put it off, overruled it, or named another project or place, other than a name that only begins like the chosen key or sounds like it, at any point, and has not since clearly asked for this issue in the chosen project again; also when the room said nothing like the key; and when the room did not ask for an issue about what this title says, whatever project it named or confirmed;
- "unsure" when a word like the key is in what the room said, but not clearly as the place to file: it describes the problem or says what the issue is about, it is in the title, it is part of a longer name or of the name of a person, a place, a team, a meeting or a thing, it is another name that only begins like the key or sounds like it, or the words can be read in two ways; when the room has not clearly answered the assistant's question, or answered someone else; and when a yes can be for something else: another issue, another question, a person in the room, or one of two questions.

Put into evidence the room's own words that you judged by, or nothing; with a yes, the words that say where to file. Put into kind what those words name: "project" when they say only where to file, which is the kind of every yes; "refused" when they decline the chosen project or the issue, or take it back; "unasked" when the room did not ask for an issue about what this title says; else "problem", "title", "person", "place", "thing", "team", "meeting", "subject" or "none". Then give the verdict.`

// ReviewProject asks client whether the room wants q's issue in the project it
// chose. An answer it cannot read is an error, never a verdict.
func ReviewProject(ctx context.Context, client llm.Client, q *ProjectQuestion) (ProjectVerdict, error) {
	ctx, cancel := context.WithTimeout(ctx, projectReviewTimeout)
	defer cancel()
	question, err := json.Marshal(q)
	if err != nil {
		return "", fmt.Errorf("the project review's question: %w", err)
	}
	// The model writes the room's words, then what they name, and only then its
	// verdict: the properties go out in the order of their names.
	raw, err := client.CompleteJSON(ctx, []llm.Message{{Role: "system", Content: projectReviewPrompt}, {Role: "user", Content: string(question)}},
		llm.JSONSchema(map[string]string{"evidence": "string", "kind": "string", "verdict": "string"}))
	if err != nil {
		return "", err
	}
	var answer struct{ Kind, Verdict string }
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("the project review's answer: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(answer.Kind))
	switch verdict := ProjectVerdict(strings.ToLower(strings.TrimSpace(answer.Verdict))); verdict {
	case ProjectNamed:
		if kind != "project" {
			return ProjectUnsure, nil
		}
		return ProjectNamed, nil
	case ProjectNotNamed:
		switch kind {
		case "refused":
			return ProjectRefused, nil
		case "unasked":
			return ProjectUnasked, nil
		}
		return ProjectNotNamed, nil
	case ProjectUnsure:
		return verdict, nil
	default:
		return "", errors.New("the project review's answer has no verdict")
	}
}

// StandsVerdict is the answer to whether a request still stands after what the
// room said later.
type StandsVerdict string

const (
	// Stands says that a careful colleague would still file the issue now.
	Stands StandsVerdict = "stands"
	// Falls says that what the room said later ends the request.
	Falls StandsVerdict = "falls"
	// StandsUnsure says that what the room said later can be meant either way.
	StandsUnsure StandsVerdict = "unsure"
	// RequestFiled says that the issue is one of those filed already, under
	// another title. It is a verdict only where the question names them.
	RequestFiled StandsVerdict = "filed"
)

// checkingTheRequest is the assistant's line that the question whether the
// request still stands puts after the room's first line: what follows it is
// what the room said later.
const checkingTheRequest = "(checking the request)"

// requestStandsPrompt is a question of its own, not the review's, since the
// review decides on a yes and its project, and this one on what came later.
const requestStandsPrompt = "You check one thing for an assistant that listens in a meeting room. The room asked the assistant to file an issue. You get the issue's title, the project it was asked for (\"chosen\"), the keys of all projects, the titles of the issues that were already filed there from this conversation, if any (\"filed\"), and the conversation: the request, and after the line of the assistant that reads \"(checking the request)\" what the room said before the issue was filed. The lines come from a speech recorder: they can hold mistakes, have no punctuation, and come from several people.\n\nDecide what those later words mean for the request. Think of a careful colleague at the keyboard, about to press the button, who hears them: would they still file this issue in this project now, without a word?\n\nThe verdict is\n- \"stands\" when they would: the later words confirm the request or say more about it or about the problem, how to see it included, or they are about something else or for someone else and leave the request as it was;\n- \"falls\" when they would not: the later words decline the issue or the project, take the request back, put it off, give it to another person, place or project, make the issue needless, ask for something other than filing it, or have the assistant hold on. Nobody has to say so directly. Look at what follows from the words if they are true, not at their tone: polite, joking or helpful words can end a request;\n- \"filed\" when one of the issues in \"filed\" is this same issue under another title: the room asked for it once, and its later words only repeat that or say more about the same problem. Another problem is another issue, also when it is much like the first one and in the same part of the product, and the request for it stands;\n- \"unsure\" when the words can be meant either way.\n\nWhere the assistant has told the room that nothing was filed and that saying the project's key files the issue, and the room then answers with the key, it wants the issue filed there: from that answer on the request stands again, whatever was said before it, and only what the room says after that answer, or in it against the issue or the project, can end it.\n\nPut into evidence the words you judged by. Put into kind one word for what they do: \"confirm\", \"detail\", \"other\" or \"ends\". Then give the verdict."

// CheckRequestStands asks client whether q's request still stands after what
// the room said later, which follows the line checkingTheRequest. An answer it
// cannot read is an error, never a verdict.
func CheckRequestStands(ctx context.Context, client llm.Client, q *ProjectQuestion) (StandsVerdict, error) {
	ctx, cancel := context.WithTimeout(ctx, projectReviewTimeout)
	defer cancel()
	question, err := json.Marshal(q)
	if err != nil {
		return "", fmt.Errorf("the request check's question: %w", err)
	}
	raw, err := client.CompleteJSON(ctx, []llm.Message{{Role: "system", Content: requestStandsPrompt}, {Role: "user", Content: string(question)}},
		llm.JSONSchema(map[string]string{"evidence": "string", "kind": "string", "verdict": "string"}))
	if err != nil {
		return "", err
	}
	var answer struct{ Verdict string }
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("the request check's answer: %w", err)
	}
	switch verdict := StandsVerdict(strings.ToLower(strings.TrimSpace(answer.Verdict))); {
	case verdict == Stands, verdict == Falls, verdict == StandsUnsure, verdict == RequestFiled && len(q.Filed) > 0:
		return verdict, nil
	default:
		return "", errors.New("the request check's answer has no verdict")
	}
}

// maxProjectAsks is how often the room gets the question about one project in
// an exchange.
const maxProjectAsks = 2

// projectAsk is the question the voice was last sent to ask the room in a
// recorder session: whether it means project, for the issue of title (as
// plainWords has it). id is the project as issueKey has it. seq is the
// meeting's last line when it was sent, and open how long that line was then.
type projectAsk struct {
	project, id, title  string
	exchange, seq, open int
	ask                 int // its place in projectState.asks
}

func (a *projectAsk) question() string { return questionOf(a.project) }

// questionOf is the unit's question about the project key.
func questionOf(key string) string { return "Do you mean the " + key + " project?" }

// holdsIn reports whether a is still a question in exchange: its own and the
// next, which a room that let the first one end opens to answer.
func (a *projectAsk) holdsIn(exchange int) bool { return exchange <= a.exchange+1 }

// sentAsk is a question sent about project (as issueKey has it; key as the
// unit said it) for the issue of title (plainWords), at line seq of the
// meeting, which was open long then and in exchange in. by is the issue that
// took the room's answer to it; the answer comes back only when that issue's
// write made nothing.
type sentAsk struct {
	project, key, title string
	seq, open, in       int
	by                  string
}

// projectState is what the unit keeps of a recorder session's filings between
// calls. It holds no words of the room, only where in the meeting's lines things
// were said, so a delete of the room's words reaches every copy of them.
type projectState struct {
	// first holds, by title, the exchange of the first call for it, until it
	// files: the review reads the meeting from there on.
	first map[string]int
	// needKey holds, by project as issueKey has it, the last line of a refusal
	// or of the question's limit: from then on only a yes after the room said
	// the key, in a later line, files in it. With allNeedKey, after a delete,
	// that holds for every project, from the meeting's first line.
	needKey    map[string]int
	allNeedKey bool
	question   *projectAsk
	// asks holds every question sent, in order. The question names only the
	// project, so one answer files one issue, whatever its title: the first
	// call whose yes it is takes it.
	asks []sentAsk
	// toldKeys holds, in order, every time the voice was told to ask the room
	// about a project or to have it say the project's key (toldKeyLocked).
	// The voice's words for the key's sentence are the unit's (for a call in
	// another project, only the unit's own words in them). Where it said a
	// question about the call's own project, asks say, with the question's
	// title. No answer is taken from them.
	toldKeys []toldKey
	// results holds, in order, each file_issue call's result that reached the
	// voice (noteTold): the voice's words after the result of a call for
	// another title can be about that result, not about a question before it.
	results []toldResult
	// times holds, by project as issueKey has it, the questions sent in
	// exchange timesIn.
	times   map[string]int
	timesIn int
	// erased is Talk.Erased when a call last read it; seen, that one did.
	erased int
	seen   bool
	// told is what a call's result last had the voice tell the room about
	// a filing, and calls how many file_issue calls of the session run:
	// Unanswered reads both. filed holds, in order, the issues filed whose
	// key the room has not been heard to get (Notice).
	told  *toldRoom
	calls int
	filed []filedRoom
}

// toldKey is a time the voice was told a line of the unit's about key: at line
// seq of the meeting, which was open long then, in exchange in. sentence is
// set where the line is that only the key files the issue, not the question.
type toldKey struct {
	key           string
	seq, open, in int
	sentence      bool
}

// toldResult is a file_issue call's result that reached the voice: the title
// of its issue, as issueKey has it, and the meeting's last line then. heard is
// how much the room had said when the call's review first read the meeting, and
// made whether the call made the issue or can have made it.
type toldResult struct {
	title      string
	seq, heard int
	made       bool
}

// toldKeyLocked notes that the voice was told, with the meeting as now, a line
// of the unit's about key: its question, or, with sentence, that only the key
// files the issue. ownWords finds where the voice said it. s.mu is held.
func (st *projectState) toldKeyLocked(key string, now Talk, sentence bool) {
	k := toldKey{key: key, seq: lastSeq(now), sentence: sentence}
	for _, l := range now.Lines {
		if l.Seq == k.seq {
			k.open, k.in = len(l.Words), l.Exchange
		}
	}
	st.toldKeys = append(st.toldKeys, k)
}

func (st *projectState) keyNeeded(project string) (seq int, needed bool) {
	if seq, needed = st.needKey[project]; needed || !st.allNeedKey {
		return seq, needed
	}
	return 0, true
}

// needKeyFrom has project need its key, said by the room after line seq,
// before anything files in it (keyNotSaid). A call that read the meeting before
// another one did never moves it back.
func (st *projectState) needKeyFrom(project string, seq int) {
	st.needKey[project] = max(st.needKey[project], seq)
}

// stateLocked is session's projectState. s.mu is held.
func (s *Set) stateLocked(session string) *projectState {
	st := s.reviews[session]
	if st == nil {
		st = &projectState{first: make(map[string]int), needKey: make(map[string]int), times: make(map[string]int)}
		s.reviews[session] = st
	}
	return st
}

// review is what reviewProject judges for a call: a filing of title in the
// project key, by the call with ID call, and the meeting's words from exchange
// from on. judged is what the review read when it let the call pass; the check
// before the write (recheck) compares it with what was said by then. yesOn is
// what judge last gave its yes on, and so the next judged.
type review struct {
	session, call, key, title string
	issue                     issueKey
	keys                      []string
	exchange, from            int
	talk                      func(from int) Talk
	deleted                   func() bool // Call.Deleted
	heard                     string
	judged, yesOn             Talk
	filed                     []string // the titles of the issues filed from what r reads when judged was judged (filedInLocked)
	took                      []int    // the questions in projectState.asks whose answer r took
	// yes is the first review's yes on the reading of the whole meeting: every
	// line, the voice's own words and the lines that can be them heard back
	// among them. held is what then held the call's write back
	// (heldFacts.reason), for the one line that Run logs.
	yes  bool
	held string
	// heardAtFirst is how much the room had said (heardSoFar) in the meeting
	// that the first review judged, or when the call was told that its issue is
	// filed already.
	heardAtFirst int
}

// read is what was said in the meeting from r.from on: the call's Talk, or, where
// it has none, what the room said in the call's exchange as one line. heard is
// how much the room had said in the whole meeting then (heardSoFar).
func (r *review) read() (t Talk, heard int) {
	if r.talk == nil {
		if strings.TrimSpace(r.heard) == "" {
			return Talk{}, 0
		}
		return Talk{Lines: []Line{{Seq: 1, Exchange: r.exchange, Words: r.heard}}}, 0
	}
	t = r.talk(0)
	heard = heardSoFar(t)
	lines := make([]Line, 0, len(t.Lines))
	for _, l := range t.Lines {
		if l.Exchange >= r.from {
			lines = append(lines, l)
		}
	}
	t.Lines = lines
	return t, heard
}

// stale reports whether words of the meeting were deleted since the call was
// made: its title and its text can hold them, so it files nothing. It takes the
// loop's lock, so never with s.mu held.
func (r *review) stale() bool { return r.deleted != nil && r.deleted() }

// kept is nil while the words of t, read before, are all still in the meeting,
// and errErased once any was deleted. Each request to a model asks it right
// before it goes out, so that none carries deleted words.
func (r *review) kept(t Talk) error {
	if now, _ := r.read(); now.Erased != t.Erased {
		return errErased
	}
	return nil
}

var errErased = errors.New("words of this meeting were deleted before the check of them went out")

// question is the review's question on t; without echoes, the lines that can be
// the voice's own words heard back are left out.
func (r *review) question(t Talk, echoes bool) *ProjectQuestion {
	q := &ProjectQuestion{Conversation: []Said{}, Projects: r.keys, Chosen: r.key, Title: r.title}
	for _, l := range t.Lines {
		if strings.TrimSpace(l.Words) == "" {
			continue
		}
		speaker := "room"
		switch l.Speaker {
		case SpeakerWispr:
			speaker = "assistant"
		case SpeakerEcho:
			if !echoes {
				continue
			}
			speaker = "room or assistant"
		}
		q.Conversation = append(q.Conversation, Said{Exchange: l.Exchange, Speaker: speaker, Words: l.Words})
	}
	return q
}

// reviewProject has a separate model say whether the room wants c's issue in
// the project c chose, before c is admitted. The model reads the meeting's
// words in order, the voice's own among them, and a yes files; what was said
// after that is judged before the write (recheck). Between calls the unit keeps
// where a refusal, a question and a delete were, not the words, so no later call
// can lose them: after a refusal, the question's limit or a delete, only a yes
// with the project's key said since files there. A word check can make a yes
// unsure; none makes a no or an unsure a yes. With no verdict nothing is filed;
// the vendor's error goes to the log alone, since the voice would tell the room
// a "no access" of the model as one of the project. A call admitAct refuses
// anyway passes.
func (s *Set) reviewProject(ctx context.Context, c *Call) Result {
	passes := Result{Status: StatusOK}
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return passes
	}
	title := strings.TrimSpace(args.Title)
	key, found := s.projectOf(c, args.Project)
	if !found || strings.TrimSpace(key) == "" || title == "" {
		return passes
	}
	if s.actConfig.NamesProject == nil {
		return errorResult(errors.New("nothing was filed: no model is set to check that the room named this project"))
	}
	r := &review{session: c.SessionID, call: c.ID, key: key, title: title, issue: issueOf(c.SessionID, key, title), keys: c.keys, exchange: c.Exchange, talk: c.Talk, deleted: c.Deleted, heard: c.Heard}
	c.reviewed = r
	if told, filed := s.filedAlready(ctx, c, r.issue, false); filed {
		_, r.heardAtFirst = r.read()
		return told
	}
	s.mu.Lock()
	st := s.stateLocked(r.session)
	first, ok := st.first[r.issue.title]
	if !ok {
		first = c.Exchange
		st.first[r.issue.title] = first
	}
	r.from = min(c.Exchange-1, first)
	s.mu.Unlock()
	var talk Talk
	talk, r.heardAtFirst = r.read()
	if told, yes := s.judge(ctx, r, talk, false); !yes {
		return told
	}
	// This can wait for a call that files the issue now.
	if told, filed := s.filedAlready(ctx, c, r.issue, true); filed {
		s.mu.Lock()
		s.settleAsksLocked(r, false)
		s.mu.Unlock()
		return told
	}
	r.judged = r.yesOn
	c.review = r
	return passes
}

// judge decides on r's call with the meeting's words in t: yes, or what the
// voice is told. The last judgment, right before a write, takes a yes for unsure
// when the room said more while the model read. It reads, beside t, t up to each
// of the room's lines that are not among the words that were judged, but the
// last (newWordsCuts); the first review reads t up to the room's lines after
// the question instead (laterWordsCuts). Each reading is also made without the
// voice's own words before a line of the room's (ownWords). When the room said
// more than one line in t, or an issue was filed from it, the model is also
// asked, side by side, whether the request still stands after what the room
// said later (requestStands): a yes files only then. What holds a write back is
// kept in r for its one log line (heldFacts); a model that fails logs its own
// line instead.
func (s *Set) judge(ctx context.Context, r *review, t Talk, last bool) (told Result, yes bool) {
	var f heldFacts
	defer func() {
		if !yes && f.decided {
			r.held = f.reason()
		}
	}()
	said := t
	if !last {
		said = s.saidTalk(r, t)
	}
	stale := r.stale()
	s.mu.Lock()
	st := s.stateLocked(r.session)
	seeLocked(st, t)
	if stale {
		s.mu.Unlock()
		f.decided, f.deleted = true, true
		return erasedResult(r.key), false
	}
	if q := st.question; q != nil && !q.holdsIn(r.exchange) {
		st.question = nil
	}
	// keySaid: the project needed its key, and the room has said it since, as
	// keyNotSaid lets the call on.
	_, keySaid := st.keyNeeded(r.issue.project)
	if refusal, stop := keyNotSaid(st, r.issue.project, r.key, t); stop {
		s.mu.Unlock()
		f.decided, f.keyNeeded = true, true
		return refusal, false
	}
	var cuts []Talk
	if last {
		cuts = newWordsCuts(r, t)
	} else {
		cuts = laterWordsCuts(st, r, t, said)
	}
	asks, toldKeys, results := slices.Clone(st.asks), slices.Clone(st.toldKeys), slices.Clone(st.results)
	filed := s.filedInLocked(r)
	// The room answered the question about this issue in another project:
	// theirs reads t with that project chosen.
	var theirs *review
	if q := st.question; q != nil && q.id != r.issue.project && q.title == r.issue.title && !pending(q, t) {
		other := *r
		other.key, other.took = q.project, nil
		theirs = &other
	}
	s.mu.Unlock()
	own := ownWords(asks, toldKeys, results, r, t)

	stands, standsErr := Stands, error(nil)
	var wg sync.WaitGroup
	if roomLines(t) > 1 || len(filed) > 0 {
		if s.actConfig.RequestStands == nil {
			return errorResult(errors.New("nothing was filed: no model is set to check that the request still stands")), false
		}
		wg.Go(func() { stands, standsErr = s.requestStands(ctx, r, t, own, titlesOf(filed)) })
	}
	verdict, kept, whole, cut, reviewErr := s.askAll(ctx, r, t, cuts, own)
	wg.Wait()
	if errors.Is(reviewErr, errErased) || errors.Is(standsErr, errErased) {
		f.decided, f.deleted = true, true
		return erasedResult(r.key), false
	}
	if !last && reviewErr == nil {
		r.yes = whole == ProjectNamed
	}
	// The review says yes only with the voice's own words kept: the room most
	// likely said yes to the voice's own offer, which is no yes to the project.
	// Unless a reading says refused, that is unsure: the unit asks its own
	// question, and right before the write the room has to say the key.
	ownYes := reviewErr == nil && kept == ProjectNamed && verdict != ProjectNamed
	withoutOwn := verdict
	if ownYes && (verdict == ProjectUnasked || verdict == ProjectNotNamed) {
		verdict = ProjectUnsure
	}
	// The request check decides only where the review would let the call file
	// or ask: a no of the review keeps its own answer, and a request check that
	// failed beside it is only logged.
	if standsErr != nil && reviewErr == nil && verdict != ProjectNamed && verdict != ProjectUnsure {
		if ctx.Err() == nil {
			s.logError("voice: check that the request of an issue still stands", "", standsErr)
		}
		standsErr = nil
	}
	if err := errors.Join(reviewErr, standsErr); err != nil {
		if ctx.Err() == nil {
			what := "voice: review the project of an issue"
			if reviewErr == nil {
				what = "voice: check that the request of an issue still stands"
			}
			s.logError(what, "", err)
		}
		if errors.Is(err, errNoVerdict) || errors.Is(err, errNoStands) {
			return errorResult(fmt.Errorf("nothing was filed: %w", err)), false
		}
		checks := "whether the room named this project"
		if reviewErr == nil {
			checks = "that the request still stands"
		}
		return resultFromError("the project review", errors.New("nothing was filed: the model that checks "+checks+" gave no answer")), false
	}
	f.decided, f.whole, f.least = true, whole, withoutOwn
	f.cutNo = slices.ContainsFunc(cut, func(v ProjectVerdict) bool { return v != ProjectNamed })
	// A no here is kept as a no to the other project too, unless a reading
	// with that project chosen is a yes. A reading with no verdict keeps it,
	// and its error is logged: the room hears only that it said no.
	yesThere := false
	if theirs != nil && (verdict == ProjectNotNamed || verdict == ProjectRefused) {
		v, _, _, err := s.ask(ctx, theirs, t, asSaid(own))
		if errors.Is(err, errErased) {
			f.deleted = true
			return erasedResult(r.key), false
		}
		yesThere = err == nil && v == ProjectNamed
		if err != nil && ctx.Err() == nil {
			s.logError("voice: review the other project of an issue", "", err)
		}
	}
	now, _ := r.read()
	if f.deleted = now.Erased != t.Erased; last && f.deleted {
		return erasedResult(r.key), false
	}
	// At the check before the write, the model's own unsure is a doubt raised
	// after the yes: by the room, or in words that can be Wispr's own.
	doubted := last && verdict == ProjectUnsure
	// What the room said later ends the request, or may: nothing is filed,
	// also where the review is unsure. A review's no keeps its own answer.
	held := stands != Stands && (verdict == ProjectNamed || verdict == ProjectUnsure)
	if held {
		f.request = stands
	}
	if last && verdict == ProjectNamed && !sameWords(now, t) {
		verdict, f.changed = ProjectUnsure, true // nobody has judged the room's last words
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st = s.stateLocked(r.session)
	seeLocked(st, now) // a delete while the model read
	// A reading that ends before the room's later words, or before its last
	// line that is not among the words that were judged, and is no yes: the
	// room's key has to come after its end. A call about no issue of the
	// room's leaves nothing in the project.
	for i, v := range cut {
		if v != ProjectNamed && verdict != ProjectUnasked && (!held || stands != RequestFiled) {
			st.needKeyFrom(r.issue.project, lastSeq(cuts[i]))
		}
	}
	if held && stands != RequestFiled {
		st.needKeyFrom(r.issue.project, lastHeard(t))
	}
	// Another call can have judged a refusal meanwhile, words were deleted,
	// or a reading before the room's later words was no yes: then neither a
	// yes nor the question can file here.
	refusal, stop := keyNotSaid(st, r.issue.project, r.key, now)
	f.keyNeeded = stop
	q := st.question
	ours := q != nil && (q.id == r.issue.project || q.title == r.issue.title)
	switch verdict {
	case ProjectNamed, ProjectUnsure:
		// The issue is one filed already under another title: nothing is
		// written, and the voice tells the room its key. As after a filing,
		// the room's answers are spent, and the question about it ends.
		if held && stands == RequestFiled {
			// An issue that the request check was told of, and that the room
			// has had undone since or has an undo of open, counts no more:
			// the call is judged again, with the issues filed now and the
			// meeting as it is now. Each round needs one more undo, so it ends.
			if slices.ContainsFunc(filed, func(fl *filing) bool { return !s.filedLocked(fl) && !fl.unanswered }) {
				f.decided = false // the judgment again keeps what held the write
				s.mu.Unlock()
				defer s.mu.Lock()
				again, _ := r.read()
				return s.judge(ctx, r, again, last)
			}
			takeAsks(st, r, t)
			if q != nil && q.id == r.issue.project && (q.title == r.issue.title && q.seq < lastSeq(t) || slices.Contains(r.took, q.ask)) {
				st.question = nil
			}
			r.took = nil // spent: settleAsksLocked gives none back
			return filedResult(filed), false
		}
		// What the room said later holds the write: nothing is filed, the
		// project's question ends, and only the key files the issue then.
		if held {
			if q != nil && q.id == r.issue.project {
				st.question = nil
			}
			return keyResult(r.key, "the room said more after the request, and it is not clear that it still wants the issue. Do not ask for a yes."), false
		}
		if !stop && verdict == ProjectNamed && !doubt(st, r, t) {
			takeAsks(st, r, t)
			r.filed, r.yesOn = titlesOf(filed), t
			return Result{Status: StatusOK}, true
		}
		// An unsure right before the write ends the project's question and
		// has the room say the key, also when it has to say it anyway.
		if doubted {
			st.needKeyFrom(r.issue.project, lastSeq(t))
			if q != nil && q.id == r.issue.project {
				st.question = nil
			}
			return keyResult(r.key, "what the room said after its yes leaves it unclear that it wants the issue in the "+r.key+" project. Do not ask for a yes."), false
		}
		if stop {
			return refusal, false
		}
	case ProjectUnasked:
		return refusedResult("Nothing was filed: the room's words hold no request for this issue that the unit could hear. Tell the room in one short sentence that you filed nothing, because you did not hear it ask for this issue, and that it can ask again. Ask no question."), false
	case ProjectNotNamed, ProjectRefused:
		answered := ours && roomSince(t, q.seq) != ""
		if answered && q.id != r.issue.project {
			// The room answered the question about this issue in another
			// project: the no is to that project, which keeps it, and the
			// question ends, unless the room's answer is a yes to that
			// project. A question the voice has not said has no answer.
			if !pending(q, t) && !yesThere {
				st.needKeyFrom(q.id, lastSeq(t))
				st.question = nil
			}
			answered = false
		}
		if _, needed := st.keyNeeded(r.issue.project); verdict == ProjectRefused || needed || answered {
			st.needKeyFrom(r.issue.project, lastSeq(t))
			if ours && q.id == r.issue.project {
				st.question = nil
			}
			// Where the room said the key that was needed, the voice says the
			// unit's sentence, so the room hears that the key files the issue.
			if keySaid {
				return keyResult(r.key, "the room said the key, and it is still not clear that it wants the issue there. If it named another project instead, call file_issue for that project."), false
			}
			// A refused where what the room said later leaves the request
			// unclear: the voice says the unit's sentence, which names the key
			// more often than the refused text.
			if verdict == ProjectRefused && (stands == Falls || stands == StandsUnsure) {
				return keyResult(r.key, "the room said more after the request, and it is not clear that it still wants the issue there. If it named another project instead, call file_issue for that project."), false
			}
			refused := refusedResult("Nothing was filed: the room said no to it or named another project. If they still want the issue, ask which project they mean: only saying the project's key, " + r.key + ", files the issue there.")
			refused.toldKey = r.key
			return refused, false
		}
		return refusedResult("Nothing was filed: the room said no to it, or named another project or none. If they still want the issue, ask which project they mean."), false
	}
	return unsureLocked(st, r, now), false
}

// heldFacts is what a judgment found that can hold a call's write back.
type heldFacts struct {
	decided   bool           // the unit decided on the room's words: no model failed
	deleted   bool           // words of the meeting were deleted while the model read
	request   StandsVerdict  // the request check's answer, where it held the write
	whole     ProjectVerdict // the reading of the whole meeting
	least     ProjectVerdict // the least sure reading of the meeting, with and without the voice's own words
	cutNo     bool           // a reading that ends before the room's later words is no yes
	changed   bool           // the room said more while the model read, right before the write
	keyNeeded bool           // the project needs its key, and the room has not said it since
}

// reason is what held a write back, for its log line: the first of these that
// f holds, in the order the judgment decides on them. A yes on the whole
// meeting that the least sure reading does not share is held by a reading
// without the words that can be the voice's own. Right before the write, the
// whole meeting's unsure is a doubt, and its no, refused or unasked are words
// changed since the yes.
func (f *heldFacts) reason() string {
	switch {
	case f.deleted:
		return "words deleted"
	case f.request != "":
		return "request " + string(f.request)
	case f.whole == ProjectNamed && f.least != ProjectNamed:
		return "review " + string(f.least)
	case f.whole == ProjectUnsure:
		return "doubt"
	case f.whole != ProjectNamed && f.whole != "":
		return "words changed"
	case f.cutNo && f.keyNeeded:
		return "reading before later words"
	case f.keyNeeded:
		return "key needed"
	case f.changed:
		return "words changed"
	}
	return "doubt"
}

// seeLocked notes a delete in t that no call has seen yet. In a session with
// state, a yes or a refusal can then be to words that are gone, so every
// project needs its key and the question goes. A t read before the last delete
// that a call saw tells nothing new. s.mu is held.
func seeLocked(st *projectState, t Talk) {
	if t.Erased > st.erased {
		if st.seen {
			st.allNeedKey, st.question = true, nil
		}
		st.erased = t.Erased
	}
	st.seen = true
}

// doubt reports why a yes on t can be to something else than r's issue in its
// project: since the last question about this issue or project that the room
// answered, or in all it read, the room said the key only as the start of a
// longer word, or a form of it that can be another project's key; the open
// question is about another project, the room has answered it, and not with
// this key; or each answer to a question about this project went to another
// issue. So a yes to KITCHEN is none to SHED, one yes files one issue, and "no,
// the other one" names no project.
func doubt(st *projectState, r *review, t Talk) bool {
	since := -1
	for _, a := range st.asks {
		// Before the room has answered a question, its yes is to earlier words.
		if (a.project == r.issue.project || a.title == r.issue.title) && roomSince(t, a.seq) != "" {
			since = a.seq
		}
	}
	words := roomSince(t, since)
	if _, onlyLonger := keyIn(words, r.key); onlyLonger || eitherKey(words, r.key, r.keys) {
		return true
	}
	if q := st.question; q != nil && q.id != r.issue.project {
		if answer := roomSince(t, q.seq); answer != "" {
			whole, _ := keyIn(answer, r.key)
			return !whole
		}
	}
	return answersTaken(st, r, t)
}

// answersTaken reports whether the room answered in t questions about r's
// project, another issue took each answer, and the room has not said the key
// since the first of them.
func answersTaken(st *projectState, r *review, t Talk) bool {
	since := -1
	for _, a := range st.asks {
		if a.project != r.issue.project || roomSince(t, a.seq) == "" {
			continue
		}
		if a.by == "" || a.by == r.issue.title {
			return false
		}
		if since < 0 {
			since = a.seq
		}
	}
	if since < 0 {
		return false
	}
	whole, _ := keyIn(roomSince(t, since), r.key)
	return !whole
}

// takeAsks has r's issue take the answers in t to questions about its project
// that no issue has taken. s.mu is held.
func takeAsks(st *projectState, r *review, t Talk) {
	for i := range st.asks {
		if a := &st.asks[i]; a.project == r.issue.project && a.by == "" && roomSince(t, a.seq) != "" {
			a.by = r.issue.title
			r.took = append(r.took, i)
		}
	}
}

// answeredBy reports whether r's filing answers q: it took the room's answer to
// q, or q was about r's issue and sent before the words that r judged.
func answeredBy(q *projectAsk, r *review) bool {
	if q.id != r.issue.project {
		return false
	}
	if q.title == r.issue.title && q.seq < lastSeq(r.judged) {
		return true
	}
	return slices.ContainsFunc(r.took, func(i int) bool { return i == q.ask })
}

// settleAsksLocked keeps the answers that r took when its issue is or can be
// in Dispatch, and else gives them back. s.mu is held.
func (s *Set) settleAsksLocked(r *review, written bool) {
	if !written {
		st := s.stateLocked(r.session)
		for _, i := range r.took {
			st.asks[i].by = ""
		}
	}
	r.took = nil
}

// unsureLocked is what an unsure review of r has the voice do, now being what
// was said by the end of the review. While the question about another project
// waits for the room, this call adds none; one about the same project is sent
// again as it is. Otherwise it is one more question about the project in this
// exchange, and past maxProjectAsks the room is asked for the key instead. The
// counts go on in the next exchange while the question is open. s.mu is held.
func unsureLocked(st *projectState, r *review, now Talk) Result {
	if q := st.question; q != nil {
		if q.id != r.issue.project && pending(q, now) {
			return refusedResult("The " + r.key + " issue was not filed: the room is asked about one project at a time, and first about " + q.project + ". This call adds no question. When they have answered, call file_issue again for the " + q.project + " issue, and then for the " + r.key + " issue.")
		}
		// The room's words, or words that can be Wispr's own, since the
		// question can be the room's answer: the question that goes again
		// then counts, also when the voice said it without the key.
		if q.id == r.issue.project && quietSince(q, now) {
			return askResult(q)
		}
	}
	if r.exchange > st.timesIn {
		if st.question == nil || r.exchange > st.timesIn+1 {
			clear(st.times)
		}
		st.timesIn = r.exchange
	}
	if st.times[r.issue.project]++; st.times[r.issue.project] > maxProjectAsks {
		st.needKeyFrom(r.issue.project, lastSeq(now))
		if q := st.question; q != nil && q.id == r.issue.project {
			st.question = nil
		}
		return keyResult(r.key, "the room was asked about the "+r.key+" project and it is still not clear. Do not ask that again.")
	}
	q := &projectAsk{project: r.key, id: r.issue.project, title: r.issue.title, exchange: r.exchange, seq: lastSeq(now), ask: len(st.asks)}
	in := 0
	for _, l := range now.Lines {
		if l.Seq == q.seq {
			q.open, in = len(l.Words), l.Exchange
		}
	}
	st.question = q
	st.asks = append(st.asks, sentAsk{project: r.issue.project, key: r.key, title: r.issue.title, seq: q.seq, open: q.open, in: in})
	return askResult(q)
}

// pending reports whether q waits for the room in t: the voice has not said the
// project's key since q was sent, or the room has not spoken after that. Of the
// voice's line that was open when q was sent, only the words it grew by count.
// Other words of the voice, such as "One moment.", do not say the question.
func pending(q *projectAsk, t Talk) bool {
	said := voiceAt(t, q.seq, q.open, q.project)
	return said < 0 || !roomAfter(t, said)
}

// voiceAt is the place in t of the voice's first words since line seq, when
// that line was open long, that hold key as a word; with no key, of its first
// words. It is -1 while the voice has said none.
func voiceAt(t Talk, seq, open int, key string) int {
	for i, l := range t.Lines {
		if l.Speaker != SpeakerWispr || l.Seq < seq {
			continue
		}
		words := l.Words
		if l.Seq == seq {
			words = words[min(open, len(words)):]
		}
		if whole, _ := keyIn(words, key); whole || key == "" && strings.TrimSpace(words) != "" {
			return i
		}
	}
	return -1
}

// roomSaid reports whether l is the room's, with words.
func roomSaid(l Line) bool { return l.Speaker == SpeakerRoom && strings.TrimSpace(l.Words) != "" }

// heardSaid reports whether l is not the voice's, with words: the room's, or
// words that can be Wispr's own heard back.
func heardSaid(l Line) bool { return l.Speaker != SpeakerWispr && strings.TrimSpace(l.Words) != "" }

// roomBetween reports whether the room speaks in t between its lines at places
// i and j.
func roomBetween(t Talk, i, j int) bool { return slices.ContainsFunc(t.Lines[i+1:j], roomSaid) }

// roomAfter reports whether the room speaks in t after its line at place i.
func roomAfter(t Talk, i int) bool { return roomBetween(t, i, len(t.Lines)) }

// quietSince reports whether t holds no words of the room, and none that can
// be Wispr's own, after q was sent.
func quietSince(q *projectAsk, t Talk) bool {
	return !slices.ContainsFunc(t.Lines, func(l Line) bool { return l.Seq > q.seq && heardSaid(l) })
}

func askResult(q *projectAsk) Result {
	r := refusedResult("Nothing was filed: it is not clear that the room means the " + q.project + " project. Ask the room only this: " + q.question() + " If they say yes, call file_issue again with " + q.project + ".")
	r.toldKey, r.question = q.project, true
	return r
}

// KeySentence is the unit's one sentence that nothing was filed and that only
// saying key files the issue there: the voice is told to say it, the loop says
// it where the voice said nothing, and it stands for the voice's words in the
// readings without them.
func KeySentence(key string) string {
	return "Nothing was filed. If you still want this issue, say the project's key: " + key + "."
}

// keyResult has the voice say the unit's sentence that only the key files the
// issue.
func keyResult(key, why string) Result {
	r := refusedResult("Nothing was filed: " + why + " Tell the room exactly this: \"" + KeySentence(key) + "\" When they say it, call file_issue again with " + key + ".")
	r.toldKey = key
	return r
}

func erasedResult(key string) Result {
	return keyResult(key, "words of this meeting were deleted while the issue was checked, so a yes in them no longer counts.")
}

// keyNotSaid is the refusal of a call for key, project as issueKey has it,
// while the room has to say the key and has not said it in t since: no review
// is asked then.
func keyNotSaid(st *projectState, project, key string, t Talk) (Result, bool) {
	seq, needed := st.keyNeeded(project)
	if !needed {
		return Result{}, false
	}
	for _, l := range t.Lines {
		if whole, _ := keyIn(l.Words, key); whole && l.Speaker == SpeakerRoom && l.Seq > seq {
			return Result{}, false
		}
	}
	return keyResult(key, "the room said no to the "+key+" project or was unsure of it, was asked about it twice, or words of this meeting were deleted, and it has not said the key since. Do not ask for a yes."), true
}

// readings are the review's questions on t: as said, and, where own changes
// it, without the voice's own words and with the unit's sentence in place of
// its words for it (withoutOwn); each with the lines that can be its words
// heard back and, where t has any, without them. The first kept readings are t
// as said.
func (r *review) readings(t Talk, own map[int]string) (qs []*ProjectQuestion, kept int) {
	talks := []Talk{t}
	if without, changed := withoutOwn(t, own); changed {
		talks = append(talks, without)
	}
	echoes := slices.ContainsFunc(t.Lines, func(l Line) bool { return l.Speaker == SpeakerEcho && strings.TrimSpace(l.Words) != "" })
	for i, talk := range talks {
		qs = append(qs, r.question(talk, true))
		if echoes {
			qs = append(qs, r.question(talk, false))
		}
		if i == 0 {
			kept = len(qs)
		}
	}
	return qs, kept
}

// withoutOwn is t with the voice's own words left out, and the unit's sentence
// in place of its words for it (ownWords). changed reports whether that is not
// t.
func withoutOwn(t Talk, own map[int]string) (without Talk, changed bool) {
	without = t
	without.Lines = make([]Line, 0, len(t.Lines))
	for _, l := range t.Lines {
		words, in := own[l.Seq]
		switch {
		case !in:
		case words == "":
			changed = true
			continue
		case words != l.Words:
			l.Words, changed = words, true
		}
		without.Lines = append(without.Lines, l)
	}
	return without, changed
}

// asSaid is own without the unit's sentence in place of the voice's words: a
// reading with another project chosen keeps them as said.
func asSaid(own map[int]string) map[int]string {
	kept := make(map[int]string, len(own))
	for seq, words := range own {
		if words == "" {
			kept[seq] = words
		}
	}
	return kept
}

// ask has the model judge r on each of its readings of t, side by side, and
// the less certain verdict holds: lines that can be the voice's own words heard
// back, and its own words before the room's, can stop a filing and never make
// one. kept is the less certain verdict of the readings that keep the voice's
// own words, and whole that of the reading of the whole meeting: every line of t.
func (s *Set) ask(ctx context.Context, r *review, t Talk, own map[int]string) (least, kept, whole ProjectVerdict, err error) {
	readings, n := r.readings(t, own)
	verdicts, errs := make([]ProjectVerdict, len(readings)), make([]error, len(readings))
	var wg sync.WaitGroup
	for i, q := range readings {
		wg.Go(func() {
			if errs[i] = r.kept(t); errs[i] == nil {
				verdicts[i], errs[i] = s.actConfig.NamesProject(ctx, q)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return "", "", "", err
	}
	rank := map[ProjectVerdict]int{ProjectNamed: 0, ProjectUnsure: 1, ProjectUnasked: 2, ProjectNotNamed: 3, ProjectRefused: 4}
	least, kept = ProjectNamed, ProjectNamed
	for i, v := range verdicts {
		k, ok := rank[v]
		if !ok {
			return "", "", "", errNoVerdict
		}
		if k > rank[least] {
			least = v
		}
		if i < n && k > rank[kept] {
			kept = v
		}
	}
	return least, kept, verdicts[0], nil
}

var errNoVerdict = errors.New("the check whether the room named this project gave no verdict")

// askAll has the model judge r on t and, side by side, on each of cuts. An
// error of any reading is the error. kept is t's verdict with the voice's own
// words kept, and whole that of the reading of the whole meeting.
func (s *Set) askAll(ctx context.Context, r *review, t Talk, cuts []Talk, own map[int]string) (verdict, kept, whole ProjectVerdict, cut []ProjectVerdict, err error) {
	talks := append([]Talk{t}, cuts...)
	verdicts, errs := make([]ProjectVerdict, len(talks)), make([]error, len(talks))
	var wg sync.WaitGroup
	for i, talk := range talks {
		if i == 0 {
			wg.Go(func() { verdicts[0], kept, whole, errs[0] = s.ask(ctx, r, talk, own) })
			continue
		}
		wg.Go(func() { verdicts[i], _, _, errs[i] = s.ask(ctx, r, talk, own) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return "", "", "", nil, err
	}
	return verdicts[0], kept, whole, verdicts[1:], nil
}

// requestStands asks the model, on each of r's readings of t, whether the
// request still stands after what the room said later, told of the issues
// filed (filed, by title); the least certain answer holds, so a take-back wins
// over "filed". "filed" with no issue filed is no verdict.
func (s *Set) requestStands(ctx context.Context, r *review, t Talk, own map[int]string, filed []string) (StandsVerdict, error) {
	// Each reading is asked this often, side by side: the model's answer to
	// the same words varies, and a single "stands" on words that end a request
	// would file.
	const asks = 2
	readings, _ := r.readings(t, own)
	verdicts, errs := make([]StandsVerdict, asks*len(readings)), make([]error, asks*len(readings))
	var wg sync.WaitGroup
	for i := range verdicts {
		q := standsQuestion(readings[i/asks])
		q.Filed = filed
		wg.Go(func() {
			if errs[i] = r.kept(t); errs[i] == nil {
				verdicts[i], errs[i] = s.actConfig.RequestStands(ctx, q)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	rank := map[StandsVerdict]int{Stands: 0, RequestFiled: 1, StandsUnsure: 2, Falls: 3}
	least := Stands
	for _, v := range verdicts {
		k, ok := rank[v]
		if !ok || v == RequestFiled && len(filed) == 0 {
			return "", errNoStands
		}
		if k > rank[least] {
			least = v
		}
	}
	return least, nil
}

var errNoStands = errors.New("the check whether the request still stands gave no verdict")

// standsQuestion is q with the line checkingTheRequest after the room's first
// line: what the room said after it is what it said later.
func standsQuestion(q *ProjectQuestion) *ProjectQuestion {
	marked := *q
	i := slices.IndexFunc(q.Conversation, func(said Said) bool { return said.Speaker == "room" })
	if i < 0 {
		return &marked
	}
	marked.Conversation = slices.Insert(slices.Clone(q.Conversation), i+1, Said{Exchange: q.Conversation[i].Exchange, Speaker: "assistant", Words: checkingTheRequest})
	return &marked
}

// ownWords holds, by line, what the readings without the voice's own words hold
// in place of its words in t before a line of the room's: nothing for its own
// words, and the unit's sentence (KeySentence) for its words where the unit
// told it that only the key of r's project files the issue (told), whatever it
// made of them. Its words for a question of the unit's about r's project and
// title (asks) are kept as said. The voice said such a line where its first
// words since the unit sent it held the key, else where it first spoke since,
// in that exchange or the next, also before t (the meeting from that exchange
// on); and, for a question, wherever it said the unit's own words for it since.
// Its first words are a question's line only where no result of a call for
// another title reached it between the question and them. For a line about
// another project, a question or that only its key files, and for a question
// about r's project asked for another title, the readings hold only the unit's
// own words (questionOf, KeySentence) in place of the voice's words that hold
// them. Other words of the voice's, such as its own offer later on or its offer
// of r's project, also in the same line, are its own: a yes to them is no yes.
// s.mu is not held: r.talk reads the meeting.
func ownWords(asks []sentAsk, told []toldKey, results []toldResult, r *review, t Talk) map[int]string {
	asked := make(map[int]bool)
	from := make(map[int]Talk)     // the meeting from an exchange on
	others := make(map[int]string) // the unit's words in a line of the voice's about another project
	// exact notes the voice's lines since seq that hold words, the unit's own.
	// For a line about r's project, or one that is only those words, the line
	// is the unit's, as said. For one about another project (other) that
	// holds more, the readings without the voice's own words hold only the
	// unit's words in its place: the rest of what the voice said with them,
	// such as its offer of r's project, is its own.
	exact := func(seq int, words string, other bool) {
		plain := plainWords(words)
		if plain == "" {
			return
		}
		for _, l := range t.Lines {
			if l.Speaker != SpeakerWispr || l.Seq < seq || !strings.Contains(plainWords(l.Words), plain) {
				continue
			}
			if !other || plainWords(l.Words) == plain {
				asked[l.Seq] = true
			} else if _, set := others[l.Seq]; !set {
				others[l.Seq] = words
			}
		}
	}
	// unit notes where the voice said the unit's line and returns that line,
	// or -1. Where mine says that the voice's first words there are not the
	// unit's line, only the unit's own words count, as for another project.
	unit := func(key string, seq, open, in int, words string, mine func(line int) bool) int {
		said := t
		if r.talk != nil && len(t.Lines) > 0 && seq < t.Lines[0].Seq {
			if _, read := from[in]; !read {
				from[in] = r.talk(in)
			}
			said = from[in]
		}
		i := voiceAt(said, seq, open, key)
		// Its first words say the line where the room spoke between them and
		// its words with the key: those are its own then, such as its offer.
		if first := voiceAt(said, seq, open, ""); i < 0 || first >= 0 && first < i && roomBetween(said, first, i) {
			i = first
		}
		ours := i >= 0 && said.Lines[i].Exchange <= in+1
		if ours && mine != nil && !mine(said.Lines[i].Seq) {
			exact(seq, words, true)
			return -1
		}
		at := -1
		if ours {
			at = said.Lines[i].Seq
			asked[at] = true
		}
		exact(seq, words, false)
		return at
	}
	// A line about another project is the unit's only where the voice said
	// the unit's own words: its first words, or its words with that key, can
	// be its own offer of r's project.
	for _, a := range asks {
		switch {
		case a.project != r.issue.project:
			exact(a.seq, questionOf(a.key), true)
		case a.title != r.issue.title:
			// Asked for another title: the voice's first words can be its
			// own offer of this one.
			exact(a.seq, questionOf(r.key), true)
		default:
			// Its first words are the question's line only where no result
			// for another title reached the voice between the question and
			// them: they can be about that result.
			unit(r.key, a.seq, a.open, a.in, questionOf(r.key), func(line int) bool {
				return !slices.ContainsFunc(results, func(f toldResult) bool {
					return f.title != r.issue.title && a.seq <= f.seq && f.seq < line
				})
			})
		}
	}
	sentence := make(map[int]string)
	for _, k := range told {
		if sameAs(k.key) != r.issue.project {
			words := questionOf(k.key)
			if k.sentence {
				words = KeySentence(k.key)
			}
			exact(k.seq, words, true)
			continue
		}
		// A question about r's project is found through asks, with its
		// title: its first words are its line only for a call with that
		// title.
		if !k.sentence {
			continue
		}
		if at := unit(k.key, k.seq, k.open, k.in, "", nil); at >= 0 {
			sentence[at] = KeySentence(k.key)
		}
	}
	own := make(map[int]string)
	for i, l := range t.Lines {
		if l.Speaker == SpeakerWispr && strings.TrimSpace(l.Words) != "" && !asked[l.Seq] && roomAfter(t, i) {
			own[l.Seq] = ""
		}
		if words, said := others[l.Seq]; said && !asked[l.Seq] && roomAfter(t, i) {
			own[l.Seq] = words
		}
		if words, said := sentence[l.Seq]; said && roomAfter(t, i) {
			own[l.Seq] = words
		}
	}
	return own
}

// roomLines counts the room's lines with words in t; echoes do not count.
func roomLines(t Talk) int {
	n := 0
	for _, l := range t.Lines {
		if roomSaid(l) {
			n++
		}
	}
	return n
}

// lastHeard is the last line in t with words that are not only the voice's.
func lastHeard(t Talk) int {
	last := 0
	for _, l := range t.Lines {
		if heardSaid(l) {
			last = max(last, l.Seq)
		}
	}
	return last
}

// laterWordsCuts is, for a call's first review, when the room has said more
// than one line since it answered the last question about r's project that the
// voice said, t up to the room's first line after that question, and t up to
// the line before the room's last line; one when they are the same. A yes in
// them is the room's before its later words. The voice said a question where
// its words in t first hold the key, also when it said the question before t
// too; with no key in t, where it first spoke since, as said has it
// (saidTalk). A question whose answer another issue took is done, and one that
// the voice said before t's lines, and not in them with its key, is not in
// what the review reads. s.mu is held.
func laterWordsCuts(st *projectState, r *review, t, said Talk) []Talk {
	since := -1 // the place in t where the voice said the question
	for _, a := range st.asks {
		if a.project != r.issue.project || a.by != "" && a.by != r.issue.title {
			continue
		}
		// The voice's first words in t with the key say the question there,
		// also when it said it before t and when those words are about
		// something else: a filing that should not be costs more than the key
		// asked for.
		if at := voiceAt(t, a.seq, a.open, r.key); at >= 0 {
			if roomAfter(t, at) {
				since = at
			}
			continue
		}
		at := voiceAt(said, a.seq, a.open, "")
		if at < 0 {
			continue
		}
		if i := slices.IndexFunc(t.Lines, func(l Line) bool { return l.Seq == said.Lines[at].Seq }); i >= 0 && roomAfter(t, i) {
			since = i
		}
	}
	if since < 0 {
		return nil
	}
	var room []int // the room's lines after the question, by their place in t
	for i, l := range t.Lines[since+1:] {
		if roomSaid(l) {
			room = append(room, since+1+i)
		}
	}
	if len(room) < 2 {
		return nil
	}
	first, before := t, t
	first.Lines, before.Lines = t.Lines[:room[0]+1], t.Lines[:room[len(room)-1]]
	if len(before.Lines) == len(first.Lines) {
		return []Talk{first}
	}
	return []Talk{first, before}
}

// newWordsCuts is, for the judgment right before the write, t up to each of the
// room's lines that are not among the words that were judged (r.judged), but
// the last: a yes in them is the room's before it said more. A line that the
// recorder wrote again with other words is not among them; one that only got
// other capitals or points is. t itself reads up to the last.
func newWordsCuts(r *review, t Talk) []Talk {
	// The same words, only ended as more lines by the recorder, hold no later
	// words: the request check reads the lines.
	if sameWords(t, r.judged) {
		return nil
	}
	judged := map[int]string{}
	for _, l := range r.judged.Lines {
		judged[l.Seq] = fmt.Sprint(l.Speaker, ":", plainWords(l.Words))
	}
	var cuts []Talk
	for i, l := range t.Lines {
		if roomSaid(l) && judged[l.Seq] != fmt.Sprint(l.Speaker, ":", plainWords(l.Words)) && roomAfter(t, i) {
			cut := t
			cut.Lines = t.Lines[:i+1]
			cuts = append(cuts, cut)
		}
	}
	return cuts
}

// saidTalk is what judge reads to find where the voice said the questions about
// r's project: t, or the meeting from the exchange of a question sent before
// t's first line, whose saying can be before t or in it.
func (s *Set) saidTalk(r *review, t Talk) Talk {
	if r.talk == nil || len(t.Lines) == 0 {
		return t
	}
	from := -1
	s.mu.Lock()
	for _, a := range s.stateLocked(r.session).asks {
		if a.project == r.issue.project && (a.by == "" || a.by == r.issue.title) && a.seq < t.Lines[0].Seq && (from < 0 || a.in < from) {
			from = a.in
		}
	}
	s.mu.Unlock()
	if from < 0 {
		return t
	}
	return r.talk(from)
}

// recheck judges a's filing once more before its write, when the meeting is not
// as it was judged (judgedAs), or the issues filed from it are not those the
// request check was told of; nil lets it write. It stops a write whose project
// the room has since to name by its key.
func (s *Set) recheck(ctx context.Context, a *Act) error {
	r := a.review
	if r == nil {
		return &writeStopped{errorResult(errors.New("nothing was filed: the project of this issue was not checked"))}
	}
	now, _ := r.read()
	s.mu.Lock()
	refusal, stop := keyNotSaid(s.stateLocked(r.session), r.issue.project, r.key, now)
	filed := titlesOf(s.filedInLocked(r))
	s.mu.Unlock()
	if stop {
		r.held = "key needed"
		return &writeStopped{refusal}
	}
	if !judgedAs(now, r.judged) || !slices.Equal(filed, r.filed) {
		told, yes := s.judge(ctx, r, now, true)
		if !yes {
			return &writeStopped{told}
		}
		r.judged = r.yesOn
	}
	return nil
}

// judgedAs reports whether a judgment of judged holds for now: none of its
// words were deleted since, and the room's are the same, unless a line it said
// is now more than one (the recorder can end an interim as two lines).
func judgedAs(now, judged Talk) bool {
	return now.Erased == judged.Erased && sameWords(now, judged) && (roomLines(now) <= 1 || roomLines(judged) > 1)
}

// ready is a write's last look at the meeting (dispatch.NewIssue.Ready): one
// read, under the loop's lock, of the words and of how often any were deleted.
// It gives errUnjudged where they are not those that recheck let through.
func (r *review) ready() func() error {
	judged := r.judged
	return func() error {
		if now, _ := r.read(); !judgedAs(now, judged) {
			return errUnjudged
		}
		return nil
	}
}

var errUnjudged = errors.New("the meeting changed after the last check of its words")

// writeStopped is a write that recheck stopped before it was sent, with what the
// voice is told.
type writeStopped struct{ result Result }

func (e *writeStopped) Error() string { return e.result.reason }

// sameWords reports whether a and b hold the same words from the room, echoes
// among them, by the same speakers, in the same order, whatever their capitals,
// points and line breaks. Wispr's own words take nothing back, and they come in
// fragments that can go on while the model reads.
func sameWords(a, b Talk) bool {
	said := func(t Talk) string {
		var text strings.Builder
		for _, l := range t.Lines {
			if l.Speaker == SpeakerWispr {
				continue
			}
			for _, word := range strings.Fields(plainWords(l.Words)) {
				fmt.Fprintf(&text, "%d:%s ", l.Speaker, word)
			}
		}
		return text.String()
	}
	return said(a) == said(b)
}

// roomSince is what the room said in t after line seq, the voice's words and
// echoes left out.
func roomSince(t Talk, seq int) string {
	var words []string
	for _, l := range t.Lines {
		if l.Seq > seq && roomSaid(l) {
			words = append(words, l.Words)
		}
	}
	return strings.Join(words, " ")
}

func lastSeq(t Talk) int {
	last := 0
	for _, l := range t.Lines {
		last = max(last, l.Seq)
	}
	return last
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

// plainWords is said in lower case, with each run of marks, hyphens and spaces
// one space: "The gate-sticks. " is "the gate sticks".
func plainWords(said string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(said), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }), " ")
}

// eitherKey reports whether said can name key's project and another one whose
// key starts with it, or the other way round: it has the shorter key as a word,
// and a longer form of it that is, starts, or starts with the longer key. With
// GARDEN and GARDENS, "The garden is cold. Gardens." names neither for sure; with
// KIT and KITCHEN, neither does "The kit is broken. Kitchens.".
func eitherKey(said, key string, keys []string) bool {
	words := lowerWords(said)
	for _, other := range keys {
		short, long := strings.ToLower(key), strings.ToLower(other)
		if len(short) > len(long) {
			short, long = long, short
		}
		if short == long || !strings.HasPrefix(long, short) || !slices.Contains(words, short) {
			continue
		}
		if slices.ContainsFunc(words, func(word string) bool {
			return word != short && strings.HasPrefix(word, short) && (strings.HasPrefix(long, word) || strings.HasPrefix(word, long))
		}) {
			return true
		}
	}
	return false
}
