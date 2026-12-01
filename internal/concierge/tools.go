package concierge

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// cannotReachDispatch is what a tool answers when Dispatch does not answer,
// or the unit has no token for it: words the voice can say as they are.
const cannotReachDispatch = "I cannot reach Dispatch yet."

// cannotReachEnvoy is a tool's answer when the unit has no Envoy session, or
// Envoy does not answer a lookup.
const cannotReachEnvoy = "I cannot reach the agents yet."

// questionNotSent is ask_agent's answer when Envoy did not take the question.
const questionNotSent = "The question did not reach the agent."

// questionRefused is ask_agent's answer when Envoy answered and refused the
// question: Envoy is reachable, so it is no outage (R10).
const questionRefused = "Envoy refused the question to that agent."

const (
	// specSummaryChars is how much of an issue's spec read_issue gives.
	specSummaryChars = 1200
	// recentEvents is how many of an issue's newest events read_issue gives.
	recentEvents = 10
	// eventsPage is how many events read_events gives at a time.
	eventsPage = 20
	// eventTextChars bounds each event's text.
	eventTextChars = 240
	// documentPage is how much of a document read_document gives at a time.
	documentPage = 8000
)

// sendTimeout bounds one ask_agent send. The send does not stop with the
// turn: the listener may already have stored the question, and its
// idempotency key makes the one send safe to finish.
const sendTimeout = 10 * time.Second

// ToolSpec is one tool as a model declares it: its name, what it does, and
// its arguments as a JSON Schema object.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

func object(required []string, properties map[string]any) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func stringArg(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func intArg(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

// toolSpecs are the tools the Concierge's model calls, every one in every
// turn: it chooses which (R5). Run takes exactly these arguments.
func toolSpecs() []ToolSpec {
	key := stringArg("The issue key, such as ABC-12.")
	return []ToolSpec{
		{
			Name:        "search_issues",
			Description: "Search Dispatch, the team's issue tracker, for the issues some words name. Use it when people describe work rather than give its key. Returns the issues found, best first. When Dispatch's slower search by meaning has not answered yet, it returns the keyword matches and a handle for search_more.",
			Parameters:  object([]string{"query"}, map[string]any{"query": stringArg("What to search for: the person's own words for the work, or your own, without the wake word.")}),
		},
		{
			Name:        "search_more",
			Description: "Wait more for the search by meaning that search_issues started, and get its issues.",
			Parameters:  object([]string{"handle"}, map[string]any{"handle": stringArg("The handle search_issues returned.")}),
		},
		{
			Name:        "read_issue",
			Description: "Read one issue: its title, status, priority, who it is assigned to, who claims it, when it last changed, its documents, the start of its spec, and its newest events.",
			Parameters:  object([]string{"key"}, map[string]any{"key": key}),
		},
		{
			Name:        "read_document",
			Description: "Read one document of an issue, such as its spec, a page of 8000 characters at a time.",
			Parameters: object([]string{"key", "document"}, map[string]any{
				"key":      key,
				"document": stringArg("The document's name, as read_issue lists it."),
				"page":     intArg("The page, from 1; 1 when not given."),
			}),
		},
		{
			Name:        "read_events",
			Description: "Read an issue's events, newest first: comments, status changes, asks and their answers, documents.",
			Parameters: object([]string{"key"}, map[string]any{
				"key":    key,
				"before": intArg("Read the events older than this one, as the last read returned it in older_than; none for the newest."),
			}),
		},
		{
			Name:        "list_projects",
			Description: "List the keys of Dispatch's projects, such as INFRA or LINUX.",
			Parameters:  object(nil, map[string]any{}),
		},
		{
			Name:        "issue_agents",
			Description: "Find the agents that work on an issue: who claims it (an agent session with its state and when it was last seen, or a person), each session that holds one of its Legion roles, with its state, and each agent that joined this meeting on it. Choose from them whom the person means; a note says when no agent works on it.",
			Parameters:  object([]string{"key"}, map[string]any{"key": key}),
		},
		{
			Name:        "find_agents",
			Description: "Find agent sessions in Envoy, the agents' messaging service: the sessions whose title or working directory holds some words, or the session that holds a role, such as a project's Legion controller or the research desk. Lists live sessions first, and sessions that are not answering, with when each was last seen, 20 at a time: a note says how many more there are.",
			Parameters: object(nil, map[string]any{
				"title":  stringArg("Words the session's title holds, such as an issue key or a project."),
				"dir":    stringArg("Words the session's working directory holds, such as a repository's name."),
				"role":   stringArg("A role's name, alone or after its project's key and a dot, such as legion-infra-controller or ABC.research; reads who holds it."),
				"offset": intArg("List from this many sessions on, as the last answer's note gives it; 0 when not given."),
			}),
		},
		{
			Name: "ask_agent",
			Description: "Ask an agent one question that only it can answer, such as what it found, or what it will do next: an agent session, by its id, such as one that issue_agents, find_agents or list_joined_agents gives, or the live holder of a role. " +
				"The answer comes later: a sound plays when it lands, and you hold it for when someone asks. Returns a task id for task_status.",
			Parameters: object([]string{"question"}, map[string]any{
				"session":   stringArg("The agent's session id. Give a session or a role."),
				"role":      stringArg("A role whose live holder gets the question."),
				"question":  stringArg("The question in the fewest words that let the agent act, quoting at most 300 characters of the room. The message carries a link to this meeting's transcript, which the agent can read: point it there for what was said, and never claim that you attach notes or a summary."),
				"issue_key": stringArg("The issue the question is about, such as ABC-12."),
			}),
		},
		{
			Name: "tell_agent",
			Description: "Tell an agent something the room wants it to know, such as a decision, a note or a request to look at something: an agent session, by its id, such as one that issue_agents, find_agents or list_joined_agents gives, or the live holder of a role. " +
				"The agent takes it as information and makes no change until a person confirms it in Dispatch. If it replies, its reply comes later with a sound. Returns a task id for task_status.",
			Parameters: object([]string{"message"}, map[string]any{
				"session":   stringArg("The agent's session id. Give a session or a role."),
				"role":      stringArg("A role whose live holder gets the message."),
				"message":   stringArg("What to tell the agent, in the fewest words that let it act, quoting at most 300 characters of the room. The message carries a link to this meeting's transcript, which the agent can read: point it there for what was said, and never claim that you attach notes or a summary."),
				"issue_key": stringArg("The issue the message is about, such as ABC-12."),
			}),
		},
		{
			Name:        "task_status",
			Description: "Read where a question or a message sent to an agent in this meeting stands, and its answer once it landed.",
			Parameters:  object([]string{"id"}, map[string]any{"id": stringArg("The task id ask_agent or tell_agent returned, or a held answer's id.")}),
		},
		{
			Name:        "list_joined_agents",
			Description: "List the agents that joined this meeting.",
			Parameters:  object(nil, map[string]any{}),
		},
		{
			Name:        "wispr_state",
			Description: "Read your own state now: whether the meeting is recorded, what your light shows and means, what your sounds mean and which may sound now, the agents' answers you hold, the hands raised, your questions to agents that wait, the agents that joined, and the voice in use.",
			Parameters:  object(nil, map[string]any{}),
		},
		{
			Name:        "wispr_help",
			Description: "Read how you work: your commands, your sounds and light, what you hear, and where the room's words go.",
			Parameters:  object(nil, map[string]any{}),
		},
		{
			Name:        "held_answer",
			Description: "Read an agent's whole written answer that you hold, or held, in this meeting, to decide what it says. To give it to the room, call speak_held: never say its words yourself.",
			Parameters:  object([]string{"id"}, map[string]any{"id": stringArg("The answer's id, from your state.")}),
		},
		{
			Name:        "speak_held",
			Description: "Speak an agent's answer that you hold to the room now, as an answer someone asked for. It stops the light and the sound for it. Its sentences count toward your answer's 3 sentences and 50 words.",
			Parameters:  object([]string{"id"}, map[string]any{"id": stringArg("The answer's id, from your state.")}),
		},
		{
			Name:        "drop_held",
			Description: "Drop an answer you hold without speaking it, as \"Wispr, never mind\" does. It stays in writing on the meeting's page.",
			Parameters:  object([]string{"id"}, map[string]any{"id": stringArg("The answer's id, from your state.")}),
		},
		{
			Name:        "transcript",
			Description: "Read this meeting's transcript, oldest first: all of it, a time range, or the lines that hold some words.",
			Parameters: object(nil, map[string]any{
				"from":  stringArg("Read from this time, UTC, such as 18:40 or 18:40:30."),
				"to":    stringArg("Read up to this time, UTC."),
				"query": stringArg("Read only the lines that hold one of these words."),
			}),
		},
		{
			Name:        "past_meetings",
			Description: "Search this recorder's earlier meetings, by their titles and summaries, newest first: each one's date, title and the start of its summary. With no query, the newest meetings.",
			Parameters:  object(nil, map[string]any{"query": stringArg("Words the meeting's title or summary holds.")}),
		},
		{
			Name:        "say",
			Description: "Say a sentence or two to the room now, while you go on working. They count toward your answer's 3 sentences and 50 words.",
			Parameters:  object([]string{"text"}, map[string]any{"text": stringArg("The sentences, for the ear.")}),
		},
		{
			Name:        "end_quietly",
			Description: "End the turn and say nothing: the words were not for you.",
			Parameters:  object(nil, map[string]any{}),
		},
	}
}

// runner runs the tools for one exchange: ask_agent's pointer names its
// meeting and the time of its question. turn is the turn the model answers,
// for the tools that speak or end it; nil outside a turn. Its fields are
// guarded by mu: a round's reads run side by side.
type runner struct {
	c    *Concierge
	x    *voice.Exchange
	turn *turnRun

	mu sync.Mutex
	// unreachable: a tool's answer said Dispatch or Envoy did not answer
	// (outOfReach).
	unreachable bool
	// searches are the full searches search_issues started, by handle,
	// which search_more waits for.
	searches map[string]*fullSearch
}

// tools gives a runner of x's tools outside a turn, as the tests and the
// acceptance driver call them.
func (c *Concierge) tools(x *voice.Exchange) *runner {
	return &runner{c: c, x: x}
}

// IssueHolder answers exactly what the issue_agents tool answers for key,
// for a caller with no exchange, such as the acceptance driver. An Envoy out
// of reach is in the answer, not in the error.
func (c *Concierge) IssueHolder(ctx context.Context, key string) (json.RawMessage, error) {
	result, err := (&runner{c: c, x: &voice.Exchange{}}).call(ctx, "issue_agents", map[string]any{"key": key})
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// Run runs one tool outside a turn. A tool that fails answers {"error":
// "..."}, which a model can say. An answer that says Dispatch or Envoy did
// not answer (outOfReach) comes with an error that wraps
// voice.ErrUnreachable, for R10's error sound; Run's other errors are an
// unknown tool or a stop, with no answer. A run is work Stop waits for
// (enter); after Stop, Run runs nothing.
func (r *runner) Run(ctx context.Context, call voice.ToolCall) (json.RawMessage, error) {
	var args map[string]any
	if err := json.Unmarshal(orEmpty(call.Args), &args); err != nil {
		return nil, fmt.Errorf("concierge: %s arguments: %w", call.Name, err)
	}
	ctx, leave, ok := r.c.enter(ctx)
	if !ok {
		return nil, errStopped
	}
	defer leave()
	result, err := r.call(ctx, call.Name, args)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result)
	if err == nil && outOfReach(result) {
		err = errOutOfReach
	}
	return raw, err
}

func orEmpty(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
}

// result runs one tool of the model's in a turn and answers its result: a
// failure, an unknown tool and a stop included, as {"error": ...}.
func (r *runner) result(ctx context.Context, name string, args map[string]any) map[string]any {
	result, err := r.call(ctx, name, args)
	switch {
	case err != nil && ctx.Err() != nil:
		return map[string]any{"error": "The turn ended."}
	case err != nil:
		return map[string]any{"error": "There is no tool " + name + "."}
	}
	return result
}

// outOfReach reports whether a tool's answer said Dispatch or Envoy did not
// answer in this run.
func (r *runner) outOfReach() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unreachable
}

// call runs one tool and answers its result, or {"error": ...}. Its error is
// an unknown tool or a stop.
func (r *runner) call(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	arg := func(key string) string {
		value, _ := args[key].(string)
		return strings.TrimSpace(value)
	}
	number := func(key string) int64 {
		switch value := args[key].(type) {
		case float64:
			return int64(value)
		case int64:
			return value
		case int:
			return int64(value)
		case string:
			n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			return n
		}
		return 0
	}
	var (
		result map[string]any
		err    error
	)
	switch name {
	case "search_issues":
		result, err = r.searchIssues(ctx, arg("query"))
	case "search_more":
		result, err = r.searchMore(ctx, arg("handle"))
	case "read_issue":
		result, err = r.readIssue(ctx, arg("key"))
	case "read_document":
		result, err = r.readDocument(ctx, arg("key"), arg("document"), number("page"))
	case "read_events":
		result, err = r.readEvents(ctx, arg("key"), number("before"))
	case "list_projects":
		result, err = r.listProjects(ctx)
	case "issue_agents":
		result, err = r.issueAgents(ctx, arg("key"))
	case "find_agents":
		result, err = r.findAgents(ctx, arg("title"), arg("dir"), arg("role"), int(number("offset")))
	case "ask_agent", "tell_agent":
		kind, text := storage.VoiceTaskQuestion, arg("question")
		if name == "tell_agent" {
			kind, text = storage.VoiceTaskNotice, arg("message")
		}
		var target agentTarget
		if target, err = sendTo(arg("session"), arg("role")); err == nil {
			result, err = r.sendAgent(ctx, &agentSend{target: target, kind: kind, text: text, issueKey: arg("issue_key")})
		}
	case "task_status":
		result, err = r.taskStatus(arg("id"))
	case "list_joined_agents":
		result = r.listJoinedAgents()
	case "wispr_state":
		result = r.c.wisprState(r.x)
	case "wispr_help":
		result = map[string]any{"help": wisprHelp}
	case "held_answer":
		result, err = r.heldAnswer(arg("id"))
	case "speak_held":
		result, err = r.speakHeld(ctx, arg("id"))
	case "drop_held":
		result, err = r.dropHeld(ctx, arg("id"))
	case "transcript":
		result, err = r.transcript(arg("from"), arg("to"), arg("query"))
	case "past_meetings":
		result, err = r.pastMeetings(arg("query"))
	case "say":
		result, err = r.say(ctx, arg("text"))
	case "end_quietly":
		result, err = r.endQuietly()
	default:
		return nil, fmt.Errorf("concierge: no tool %q", name)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		// An issue read Dispatch answers not-found is an answer, not a
		// failure: a key said in the room that names no issue is no reason to
		// log. A not-found on any other route is, since a wrong Dispatch URL
		// answers every route that way.
		var refused *dispatch.APIError
		var told *toldError
		if !errors.As(err, &told) && (!errors.As(err, &refused) || refused.Status != http.StatusNotFound || refused.Route != "issue") {
			r.c.logger.Warn("concierge tool failed", "tool", name, "error", err)
		}
		result = map[string]any{"error": toolError(err)}
	}
	if outOfReach(result) {
		r.mu.Lock()
		r.unreachable = true
		r.mu.Unlock()
	}
	return result, nil
}

// outOfReach reports whether a tool's answer says Dispatch or Envoy did not
// answer: R10's error sound.
func outOfReach(result map[string]any) bool {
	switch result["error"] {
	case cannotReachDispatch, cannotReachEnvoy, questionNotSent:
		return true
	}
	return result["note"] == cannotReachEnvoy
}

// somethingWrong is a tool's answer for a failure on the recorder itself.
const somethingWrong = "Something went wrong on the recorder."

// noSuchIssue is what the model is told of an issue Dispatch does not have.
const noSuchIssue = "Dispatch has no such issue."

// searchIsSlow is what the model is told of a search that found nothing in
// its time: no outage (R10).
const searchIsSlow = "Dispatch's search found nothing in its time."

// toolError is what a model is told of a failure: a bad key as such,
// Dispatch's not-found as such, a Dispatch that does not answer or refuses
// the unit as out of reach, a search past its bound as slow, and a failure
// on the recorder itself as that.
func toolError(err error) string {
	var told *toldError
	var refused *dispatch.APIError
	switch {
	case errors.As(err, &told):
		return told.text
	case errors.Is(err, dispatch.ErrBadIssueKey):
		return "That is not an issue key; an issue key looks like ABC-12."
	case dispatch.IsNotFound(err):
		return noSuchIssue
	case errors.Is(err, errSearchSlow):
		return searchIsSlow
	case errors.Is(err, dispatch.ErrUnreachable), errors.As(err, &refused):
		return cannotReachDispatch
	default:
		return somethingWrong
	}
}

// toldError is a failure whose text the model gets as it is.
type toldError struct{ text string }

func (e *toldError) Error() string { return e.text }

func tell(format string, args ...any) error { return &toldError{text: fmt.Sprintf(format, args...)} }

// recordsOrTell is Dispatch's record with each read bounded by callBound,
// each keyword search by keywordBound and each full search by searchBound,
// or a tool answer that Dispatch cannot be reached.
func (r *runner) recordsOrTell() (Records, error) {
	if r.c.records == nil {
		return nil, tell(cannotReachDispatch)
	}
	return boundedRecords{inner: r.c.records, bound: r.c.callBound, keywordBound: r.c.keywordBound, searchBound: r.c.searchBound}, nil
}

// fullSearch is one of Dispatch's full searches, words and meaning, that a
// search_issues started: done closes once hits or err is set. kwErr is how
// the keyword search beside it failed, nil when it answered: a refusal
// there is the outcome when the full search fails too (R10).
type fullSearch struct {
	done  chan struct{}
	hits  []dispatch.SearchHit
	err   error
	kwErr error
}

// failed is a full search's failure joined with its keyword search's: a
// refusal of either is an outage, whatever the other did in its time (R10),
// the full search's first; when both ran past their bounds, the search is
// slow.
func (f *fullSearch) failed() error {
	switch {
	case refusal(f.err):
		return f.err
	case refusal(f.kwErr):
		return f.kwErr
	case f.kwErr == nil || errors.Is(f.kwErr, errSearchSlow):
		return f.err
	}
	return f.kwErr
}

// refusal reports whether err says Dispatch did not answer or refused the
// unit: an outage (R10), as toolError words it.
func refusal(err error) bool {
	var refused *dispatch.APIError
	return errors.Is(err, dispatch.ErrUnreachable) || errors.As(err, &refused)
}

// searchIssues runs Dispatch's keyword search and its full search, words and
// meaning, at once, both for query as the model gave it, and takes each as
// it comes. The full search is the answer as soon as it answers within
// c.searchWait; else the keyword matches are, once they came, with a handle
// for search_more, and the full search goes on within its own bound
// (searchBound): it took 12 to 15 s on 2026-11-30. A search that found
// nothing in its time is slow, not Dispatch out of reach (R10).
func (r *runner) searchIssues(ctx context.Context, query string) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	query = withinSearchLength(strings.Join(strings.Fields(query), " "))
	if utf8.RuneCountInString(query) < 2 {
		return nil, tell("Search for what? Give the words of the search.")
	}
	full := &fullSearch{done: make(chan struct{})}
	go func() {
		defer close(full.done)
		full.hits, full.err = records.Search(ctx, query, 10)
	}()
	type keywordResult struct {
		hits []dispatch.SearchHit
		err  error
	}
	keywords := make(chan keywordResult, 1)
	go func() {
		hits, err := records.SearchKeywords(ctx, query, 10)
		keywords <- keywordResult{hits, err}
	}()
	waited := time.NewTimer(r.c.searchWait)
	defer waited.Stop()
	var (
		kw       *keywordResult // the keyword search's, once it came
		fullDone = full.done    // nil once the full search failed
		late     bool           // searchWait has passed
	)
	for fullDone != nil && (kw == nil || !late) {
		select {
		case <-fullDone:
			if full.err == nil {
				return map[string]any{"issues": issuesOf(full.hits)}, nil
			}
			fullDone = nil
			if kw == nil { // the keyword matches answer: wait for them
				select {
				case got := <-keywords:
					kw = &got
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		case got := <-keywords:
			kw = &got
		case <-waited.C:
			late = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	kwHits, kwErr := kw.hits, kw.err
	full.kwErr = kwErr
	if fullDone == nil {
		if kwErr == nil {
			r.c.logger.Info("concierge's full search failed; the keyword matches answer", "error", full.err)
			return map[string]any{"issues": issuesOf(kwHits), "by": "keywords"}, nil
		}
		if errors.Is(full.err, errSearchSlow) && errors.Is(kwErr, errSearchSlow) {
			return map[string]any{"issues": []map[string]any{}, "note": searchIsSlow}, nil
		}
		return nil, full.failed()
	}
	handle := r.keepSearch(full)
	result := map[string]any{"more": handle}
	if kwErr == nil {
		result["issues"], result["by"] = issuesOf(kwHits), "keywords"
		result["note"] = "These are keyword matches. The search by meaning has not answered yet: call search_more with this handle for its issues."
	} else {
		result["issues"] = []map[string]any{}
		result["note"] = "Dispatch's search has not answered yet: call search_more with this handle for its issues."
	}
	return result, nil
}

// keepSearch keeps full under a new handle, for search_more.
func (r *runner) keepSearch(full *fullSearch) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.searches == nil {
		r.searches = map[string]*fullSearch{}
	}
	handle := fmt.Sprintf("search-%d", len(r.searches)+1)
	r.searches[handle] = full
	return handle
}

// searchMore gives the full search of handle: its result as soon as it has
// completed, whatever time is left. Else it waits up to c.searchMoreWait,
// and never past the turn's deadline less wordsMargin: a full search that
// took longer than the turn left the model nothing to say (row 8 of the
// review of 2026-11-30, replayed). When the full search fails, or does not
// answer in the turn, a refusal of the keyword search beside it is the
// answer: an outage (R10), not a slow search.
func (r *runner) searchMore(ctx context.Context, handle string) (map[string]any, error) {
	r.mu.Lock()
	full := r.searches[handle]
	r.mu.Unlock()
	if full == nil {
		return nil, tell("This turn started no search with that handle.")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	completed := func() (map[string]any, error) {
		if full.err != nil {
			return nil, full.failed()
		}
		return map[string]any{"issues": issuesOf(full.hits)}, nil
	}
	stillWaiting := func() (map[string]any, error) {
		select {
		case <-full.done: // it completed as the wait ended
			return completed()
		default:
		}
		if refusal(full.kwErr) {
			return nil, full.kwErr // the keywords refused, and the full search gave nothing in the turn
		}
		return map[string]any{"issues": []map[string]any{}, "note": "The search by meaning has still not answered in this turn: answer from what you have."}, nil
	}
	wait := r.c.searchMoreWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)-wordsMargin)
	}
	if wait <= 0 {
		return stillWaiting()
	}
	waited := time.NewTimer(wait)
	defer waited.Stop()
	select {
	case <-full.done:
		return completed()
	case <-waited.C:
		return stillWaiting()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// issuesOf is a search's issues, best first and once each, at most five,
// each with its best score.
func issuesOf(hits []dispatch.SearchHit) []map[string]any {
	issues := []map[string]any{}
	best := map[string]float64{}
	for i := range hits {
		hit := &hits[i]
		if hit.IssueKey == "" {
			continue
		}
		if score, seen := best[hit.IssueKey]; seen {
			best[hit.IssueKey] = max(score, hit.Score)
			continue
		}
		best[hit.IssueKey] = hit.Score
		if len(issues) < 5 {
			issues = append(issues, map[string]any{"key": hit.IssueKey, "title": statusesInWords(hit.Title), "status": spokenStatus(hit.Status), "match": statusesInWords(hit.Snippet)})
		}
	}
	for _, issue := range issues {
		issue["score"] = best[issue["key"].(string)]
	}
	return issues
}

// readIssue is read_issue: the issue's fields, who claims it with Dispatch's
// judgment of that session, its documents, the start of its spec and its
// newest events, each with its age.
func (r *runner) readIssue(ctx context.Context, key string) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	key, err = dispatch.NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	issue, err := records.Issue(ctx, key)
	if err != nil {
		return nil, err
	}
	now := r.c.now()
	// The person the issue is assigned to is named as such: the model took
	// a field named "assignee" for who holds the issue, which only
	// issue_agents says.
	result := map[string]any{
		"key": issue.Key, "title": statusesInWords(issue.Title), "status": spokenStatus(issue.Status), "priority": issue.Priority,
		"assigned_to": issue.Assignee, "parent": issue.Parent, "open_asks": issue.OpenAsks,
	}
	if !issue.UpdatedAt.IsZero() {
		result["updated_ago"] = ago(now, issue.UpdatedAt)
	}
	if claim := issue.Claim; claim != nil {
		claimed := map[string]any{"by": sessionName(claim.Actor.Title(), issue.Key), "kind": claim.Actor.Kind}
		if !claim.At.IsZero() {
			claimed["since"] = ago(now, claim.At)
		}
		if issue.HolderState != "" {
			claimed["state"] = issue.HolderState
		}
		if issue.LastSeen != nil {
			claimed["last_seen"] = ago(now, *issue.LastSeen)
		}
		result["claimed"] = claimed
	}
	documents := make([]string, 0, len(issue.Artifacts))
	for _, artifact := range issue.Artifacts {
		documents = append(documents, artifact.Slug)
	}
	result["documents"] = documents
	if slug := issue.PrimaryDocument(); slug != "" {
		switch spec, err := records.DocumentText(ctx, issue.Key, slug); {
		case err == nil:
			result["spec_summary"] = statusesInWords(cut(spec, specSummaryChars))
		case ctx.Err() == nil:
			// A read whose context ended (a stop, the answer's bound) is no
			// failure of Dispatch's; a hung Dispatch ends at callBound with
			// an error of its own, logged here.
			r.c.logger.Warn("concierge could not read an issue's spec", "issue", issue.Key, "error", err)
		}
	}
	events, err := records.Events(ctx, issue.Key, 0, recentEvents)
	if err != nil {
		return nil, err
	}
	result["recent_events"] = eventsOf(events, issue.Key, now)
	return result, nil
}

// eventsOf is events as the model reads them: each one's kind, age, author
// and words, and its place in the issue's sequence.
func eventsOf(events []dispatch.Event, key string, now time.Time) []map[string]any {
	read := make([]map[string]any, 0, len(events))
	for i := range events {
		event := &events[i]
		entry := map[string]any{"type": event.Type, "when": ago(now, event.CreatedAt), "by": sessionName(event.Actor.Title(), key), "seq": event.Seq}
		if text := eventText(event.Payload); text != "" {
			entry["text"] = statusesInWords(cut(text, eventTextChars))
		}
		read = append(read, entry)
	}
	return read
}

// readDocument is read_document: page page, from 1, of document slug of the
// issue, documentPage characters at a time.
func (r *runner) readDocument(ctx context.Context, key, slug string, page int64) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	key, err = dispatch.NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	if slug == "" {
		return nil, tell("Read which document? Give its name, as read_issue lists it.")
	}
	text, err := records.DocumentText(ctx, key, slug)
	if err != nil {
		return nil, err
	}
	runes := []rune(statusesInWords(text))
	pages := max(1, (len(runes)+documentPage-1)/documentPage)
	page = max(page, 1)
	if page > int64(pages) {
		return nil, tell("That document has %d pages.", pages)
	}
	from := int(page-1) * documentPage
	return map[string]any{"key": key, "document": slug, "page": page, "pages": pages, "text": string(runes[from:min(from+documentPage, len(runes))])}, nil
}

// readEvents is read_events: the issue's newest eventsPage events, or those
// before event before, newest first, with where the next older page starts.
func (r *runner) readEvents(ctx context.Context, key string, before int64) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	key, err = dispatch.NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	events, err := records.Events(ctx, key, max(before, 0), eventsPage)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"key": key, "events": eventsOf(events, key, r.c.now())}
	if len(events) == eventsPage {
		oldest := events[0].Seq
		for i := range events {
			oldest = min(oldest, events[i].Seq)
		}
		result["older_than"] = oldest
	}
	return result, nil
}

// listProjects is list_projects: Dispatch's project keys.
func (r *runner) listProjects(ctx context.Context) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	keys, err := records.Projects(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"projects": keys}, nil
}

// eventText is what an event says in words: a comment's body, an ask's
// question and answer, a document's name, without a file extension, which
// the ear hears as "spec dot md" and R8 refuses.
func eventText(payload json.RawMessage) string {
	var fields map[string]any
	if json.Unmarshal(payload, &fields) != nil {
		return ""
	}
	var parts []string
	for _, key := range []string{"body", "question", "name", "title", "reason"} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			value = strings.TrimSpace(value)
			if key == "name" {
				value = earFileName.ReplaceAllStringFunc(value, func(name string) string { return name[:strings.LastIndexByte(name, '.')] })
			}
			parts = append(parts, value)
		}
	}
	if answer, ok := fields["answer"].(map[string]any); ok {
		if text, ok := answer["text"].(string); ok && text != "" {
			parts = append(parts, "Answer: "+text)
		} else if selected, ok := answer["selected"].([]any); ok && len(selected) > 0 {
			var chosen []string
			for _, option := range selected {
				if s, ok := option.(string); ok {
					chosen = append(chosen, s)
				}
			}
			parts = append(parts, "Answer: "+strings.Join(chosen, ", "))
		}
	}
	return strings.Join(parts, " ")
}

// cut keeps the first max bytes of s, at a rune boundary, with an ellipsis
// when it cut anything.
func cut(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	end := max
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

// noAgentWorksIt is issue_agents' note for an issue that no agent session
// claims, holds a Legion role of, or joined the meeting on.
const noAgentWorksIt = "No agent works on this issue now."

// rolesUnread is issue_agents' note when Dispatch did not give the issue's
// Legion role holders; the claim is given all the same.
const rolesUnread = "I could not read the issue's Legion roles."

// issueAgents is issue_agents (R7): the issue's claim, with holder_state and
// last_seen, every Legion role holder Dispatch publishes for the issue, and
// each agent that joined the meeting on it (R17), each with its state. The
// model chooses whom to ask: no code ranks them. The person the issue is
// assigned to is named as such, never as a holder. A session Dispatch judged
// (the claim's holder_state) is in Dispatch's state, which ask_agent and
// tell_agent then take (judgedByDispatch); every other session is in the
// state Envoy's registry reads it in, within holderBound. A session Envoy
// refuses as no session it can hold (400) is left out, and an Envoy that
// does not answer is the out-of-reach note, R10's error sound.
func (r *runner) issueAgents(ctx context.Context, key string) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	key, err = dispatch.NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	issue, err := records.Issue(ctx, key)
	if err != nil {
		return nil, err
	}
	read, cancel := context.WithTimeout(ctx, r.c.holderBound)
	defer cancel()
	look := &agentLookups{r: r, ctx: read, key: issue.Key, agents: r.c.currentAgents(), known: map[string]*envoy.SessionInfo{}}
	if look.agents != nil {
		look.own = look.agents.ID()
	}
	result := map[string]any{"key": issue.Key}
	if issue.Assignee != "" {
		result["assigned_to"] = issue.Assignee
	}
	if issue.Claim != nil {
		result["claim"] = look.claim(issue)
	}
	holders, err := records.RoleHolders(read, issue.Key)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.c.logger.Warn("concierge could not read an issue's role holders", "issue", issue.Key, "error", err)
		result["note"] = rolesUnread
	}
	var roles []map[string]any
	for _, holder := range holders {
		if entry := look.entry(holder.Session, "", "state"); entry != nil {
			entry["role"] = holder.Role
			roles = append(roles, entry)
		}
	}
	if len(roles) > 0 {
		result["roles"] = roles
	}
	var joined []map[string]any
	if r.c.joined != nil {
		for _, agent := range r.c.joined() {
			if agent.IssueKey != issue.Key {
				continue
			}
			if entry := look.entry(agent.SessionID, agent.Title, "state"); entry != nil {
				joined = append(joined, entry)
			}
		}
	}
	if len(joined) > 0 {
		result["joined"] = joined
	}
	switch {
	case look.outOfReach:
		result["note"] = cannotReachEnvoy
	case issue.Claim == nil && len(roles) == 0 && len(joined) == 0 && err == nil:
		result["note"] = noAgentWorksIt
	}
	return result, nil
}

// agentLookups reads the state of each session issue_agents lists, once:
// Dispatch's judgment of the claim's session, else Envoy's registry. known
// holds each session read, nil for one Envoy refused; outOfReach is set when
// Envoy did not answer, or the unit has no Envoy session.
type agentLookups struct {
	r          *runner
	ctx        context.Context
	key        string
	agents     Agents
	own        string
	known      map[string]*envoy.SessionInfo
	outOfReach bool
}

// claim is issue's claim as the model reads it: a person's as such; a
// session's with its holder_state and last_seen, Dispatch's when Dispatch
// judged it (live, unresponsive or gone), else Envoy's; and an id that is no
// agent session, such as the Legion daemon's writer, or one Envoy refuses,
// as a claimant whose state nobody knows, looked up nowhere.
func (l *agentLookups) claim(issue *dispatch.Issue) map[string]any {
	claimant := &issue.Claim.Actor
	unknown := map[string]any{"claimant": claimant.ID, "holder_state": "unknown"}
	switch {
	case claimant.Kind != "session":
		return map[string]any{"person": claimant.ID}
	case !agentSession(claimant.ID) || claimant.ID == l.own:
		return unknown
	}
	switch state := envoy.SessionState(issue.HolderState); state {
	case envoy.StateLive, envoy.StateUnresponsive, envoy.StateGone:
		info := &envoy.SessionInfo{SessionID: claimant.ID, State: state, Title: claimant.Origin.SessionTitle}
		if issue.LastSeen != nil {
			info.LastSeen = *issue.LastSeen
		}
		l.known[claimant.ID] = info
		l.r.c.judgedByDispatch(l.r.x, claimant.ID, state)
	}
	if entry := l.entry(claimant.ID, claimant.Origin.SessionTitle, "holder_state"); entry != nil {
		return entry
	}
	return unknown
}

// entry is session id as issue_agents lists it: its id, its title as said of
// the issue (sessionName; title, when set, over Envoy's), its state under
// field, and when it was last seen; nil for an id that is no agent session,
// the unit's own, or one Envoy refuses.
func (l *agentLookups) entry(id, title, field string) map[string]any {
	if !agentSession(id) || id == l.own {
		return nil
	}
	info, read := l.known[id]
	if !read {
		info = l.lookup(id)
		l.known[id] = info
	}
	if info == nil {
		return nil
	}
	entry := map[string]any{"session": id, field: string(info.State)}
	if name := sessionName(cmp.Or(title, info.Title), l.key); name != "" {
		entry["title"] = name
	}
	if !info.LastSeen.IsZero() {
		entry["last_seen"] = ago(l.r.c.now(), info.LastSeen)
	}
	return entry
}

// lookup reads session id from Envoy's registry: nil for an id it refuses,
// state unknown when it does not answer.
func (l *agentLookups) lookup(id string) *envoy.SessionInfo {
	if l.agents != nil {
		info, err := l.r.c.lookup(l.ctx, l.agents, id)
		switch {
		case err == nil:
			return &info
		case refusedID(err):
			return nil
		}
		l.r.c.logger.Warn("concierge could not read an agent's liveness", "session", id, "error", err)
	}
	l.outOfReach = true
	return &envoy.SessionInfo{SessionID: id, State: "unknown"}
}

// agentSession reports whether id can be a session in Envoy's registry: one
// the Envoy client sends (envoy.ValidSessionID), with no ":", which no
// registry key holds. The Legion daemon's own writer, legion-daemon:<PROJECT>,
// is such an id: Envoy's registry answered 400 for it.
func agentSession(id string) bool {
	return envoy.ValidSessionID(id) == nil && !strings.Contains(id, ":")
}

// refusedID reports whether a lookup's error is Envoy's registry refusing the
// id as no session it can hold (400). A 401, 403 or 429 refuses the unit, so
// the agents are out of reach.
func refusedID(err error) bool {
	var refusal *envoy.ListenerError
	return errors.As(err, &refusal) && refusal.Status == http.StatusBadRequest
}

// sentAsk is an exchange's newest question to an agent: its task, its Envoy
// event ("" when Envoy did not name it), and its askBase.
type sentAsk struct{ task, event, base string }

// unsentAsk is a send Envoy did not confirm: its idempotency key and when it
// was asked.
type unsentAsk struct {
	key string
	at  time.Time
}

// clock writes d as m:ss, or h:mm:ss from an hour.
func clock(d time.Duration) string {
	seconds := int(d / time.Second)
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

func (r *runner) taskStatus(id string) (map[string]any, error) {
	// Read with no write after its send between (persistMu), and named by
	// its address: the id and holder its writes give it.
	r.c.persistMu.Lock()
	task, err := r.c.task(id)
	address, holder := r.c.addressOf(&task)
	r.c.persistMu.Unlock()
	if errors.Is(err, sql.ErrNoRows) || (err == nil && task.SessionID != r.x.SessionID) {
		return nil, tell("This meeting asked no question with that task id.")
	}
	if err != nil {
		return nil, fmt.Errorf("read task %s: %w", id, err)
	}
	result := map[string]any{
		"task_id": address, "kind": string(task.Kind), "to": task.Target, "state": string(task.State), "issue_key": task.IssueKey,
		"holder": strings.TrimPrefix(holder, "session:"), "asked": ago(r.c.now(), task.AskedAt),
		"spoken": task.SpokenAt != nil,
	}
	if task.AnswerWritten != "" {
		result["answer"] = statusesInWords(task.AnswerWritten)
	}
	return result, nil
}

func (r *runner) listJoinedAgents() map[string]any {
	agents := []map[string]any{}
	if r.c.joined != nil {
		for _, agent := range r.c.joined() {
			agents = append(agents, map[string]any{"session": agent.SessionID, "title": sessionName(agent.Title, agent.IssueKey), "issue_key": agent.IssueKey})
		}
	}
	return map[string]any{"agents": agents}
}

// namedFor is how long the Concierge keeps what it read or heard for an
// exchange: longer than any exchange.
const namedFor = time.Hour

// dispatchJudged is the agent sessions Dispatch judged in one exchange, each
// with the state Dispatch read it in.
type dispatchJudged struct {
	at       time.Time
	sessions map[string]envoy.SessionState
}

// exchangeKey names one exchange: its meeting and its wake.
func exchangeKey(x *voice.Exchange) string {
	return x.SessionID + "|" + x.WakeAt.UTC().Format(time.RFC3339Nano)
}

// judgedByDispatch keeps the state Dispatch read session in, as issue_agents
// gave it in x, so that ask_agent and tell_agent send to a session Dispatch
// read running while Envoy's registry calls it gone, as it does for under a
// second while a Legion session restarts. It never refuses a target. An
// exchange heard before its recording session existed keeps its judgments
// under no session id; dispatchState reads both.
func (c *Concierge) judgedByDispatch(x *voice.Exchange, session string, state envoy.SessionState) {
	if x.SessionID == "" && x.WakeAt.IsZero() {
		return // no exchange, as IssueHolder's
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if closed, _ := c.closedLocked(x.SessionID); x.SessionID != "" && closed {
		return
	}
	for key, entry := range c.judged {
		if now.Sub(entry.at) > namedFor {
			delete(c.judged, key)
		}
	}
	key := exchangeKey(x)
	entry, ok := c.judged[key]
	if !ok {
		entry = &dispatchJudged{at: now, sessions: map[string]envoy.SessionState{}}
		c.judged[key] = entry
	}
	entry.sessions[session] = state
}

// dispatchState is the state Dispatch read session in, as issue_agents gave
// it in x, by x's session or, for a read made before that session existed,
// by its wake alone; empty where Dispatch judged it in neither.
func (c *Concierge) dispatchState(x *voice.Exchange, session string) envoy.SessionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range []string{exchangeKey(x), exchangeKey(&voice.Exchange{WakeAt: x.WakeAt})} {
		if entry, ok := c.judged[key]; ok {
			if state, judged := entry.sessions[session]; judged {
				return state
			}
		}
	}
	return ""
}

// roleSend is the in-flight key of the messages on their way to a role: no
// session id, as none holds a ":".
const roleSend = "role:"

// sending counts the messages on their way to agent session session, or,
// under roleSend, to a role.
func (c *Concierge) sending(session string, delta int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inflight[session] += delta
	if c.inflight[session] <= 0 {
		delete(c.inflight, session)
	}
}

// task reads a task by its id, or by the Envoy event of its question while
// the task still holds its local id, or by the event of the request its
// agent got to reply again with in_reply_to. The lead is read before the
// ledger: a rekey lands in the row before its lead goes (landedLocked), so a
// lead read here names the local id, or the row already has the event.
func (c *Concierge) task(id string) (storage.VoiceTask, error) {
	c.mu.Lock()
	local, sent := c.sentAs[id]
	asked, again := c.againFor[id]
	c.mu.Unlock()
	switch {
	case sent:
		task, err := c.store.VoiceTask(local)
		if !errors.Is(err, sql.ErrNoRows) {
			return task, err
		}
	case again:
		return c.task(asked)
	}
	return c.store.VoiceTask(id)
}
