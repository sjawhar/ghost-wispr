package concierge

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// cannotReachDispatch is what a tool answers when Dispatch does not answer,
// or the unit has no token for it: words the voice can say as they are.
const cannotReachDispatch = "I cannot reach Dispatch yet."

// holderUnread is issue_holder's answer when the history it needs to name
// the holder could not be read in time: no holder is named, nobody is asked,
// and the voice says it could not read who holds the issue (R8).
const holderUnread = "I could not read who works on that issue."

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
	// holderPage is how many events issue_holder reads at a time:
	// Dispatch's largest page.
	holderPage = 200
	// holderPages bounds how many pages issue_holder reads: 600 events, the
	// whole history of 1880 of the 2069 open issues read on 2026-11-25.
	holderPages = 3
	// maxQuestionChars bounds an ask_agent question, the room's words that
	// leave the unit (R7).
	maxQuestionChars = 300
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
			Name:        "issue_holder",
			Description: "Find who works on an issue: a live agent session that can be asked, an agent session that is not answering, a person, nobody, or a holder nobody knows.",
			Parameters:  object([]string{"key"}, map[string]any{"key": key}),
		},
		{
			Name: "ask_agent",
			Description: "Ask an agent session one question that only it can answer, such as what it found, or what it will do next. " +
				"The answer comes later: a sound plays when it lands, and you hold it for when someone asks. Returns a task id for task_status.",
			Parameters: object([]string{"session", "question"}, map[string]any{
				"session":   stringArg("The agent's session id, from issue_holder or list_joined_agents."),
				"question":  stringArg("The question in the fewest words, quoting the room only where needed. The message carries a link to this meeting's transcript, which the agent can read: point it there for what was said, and never claim that you attach notes or a summary."),
				"issue_key": stringArg("The issue the question is about, such as ABC-12."),
			}),
		},
		{
			Name:        "task_status",
			Description: "Read where a question asked with ask_agent in this meeting stands, and its answer once it landed.",
			Parameters:  object([]string{"id"}, map[string]any{"id": stringArg("The task id ask_agent returned, or a held answer's id.")}),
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

// IssueHolder answers exactly what the issue_holder tool answers for key, for
// a caller with no exchange, such as the acceptance driver. The session it
// names is made askable for no exchange. An Envoy out of reach is in the
// answer, not in the error.
func (c *Concierge) IssueHolder(ctx context.Context, key string) (json.RawMessage, error) {
	result, err := (&runner{c: c, x: &voice.Exchange{}}).call(ctx, "issue_holder", map[string]any{"key": key})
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
	case "issue_holder":
		result, err = r.issueHolder(ctx, arg("key"))
	case "ask_agent":
		result, err = r.askAgent(ctx, arg("session"), arg("question"), arg("issue_key"))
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
	// issue_holder says.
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

// issueHolder is R5's holder of key: an agent that joined the meeting on it
// (R17), else its claim's holder, else the session that works it.
func (r *runner) issueHolder(ctx context.Context, key string) (map[string]any, error) {
	records, err := r.recordsOrTell()
	if err != nil {
		return nil, err
	}
	key, err = dispatch.NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	if agent, ok := r.c.joinedOn(key); ok {
		return r.sessionHolder(ctx, key, agent.SessionID, agent.Title), nil
	}
	issue, err := records.Issue(ctx, key)
	if err != nil {
		return nil, err
	}
	if issue.Claim != nil {
		return r.claimHolder(ctx, issue), nil
	}
	return r.workerHolder(ctx, records, issue)
}

// claimHolder is the holder of issue's claim: a person, or a session as
// Dispatch judged it (holder_state, last_seen): live, unresponsive or gone.
// Envoy's registry is asked only when Dispatch could not judge (unknown, or a
// Dispatch that names no holder_state). A claim by an id that is no agent
// session's, such as the Legion daemon's, is a holder nobody knows.
func (r *runner) claimHolder(ctx context.Context, issue *dispatch.Issue) map[string]any {
	claimant := &issue.Claim.Actor
	switch {
	case claimant.Kind != "session":
		return map[string]any{"holder": "person", "person": claimant.ID}
	case !agentSession(claimant.ID):
		return unknownHolder()
	}
	switch state := envoy.SessionState(issue.HolderState); state {
	case envoy.StateLive, envoy.StateUnresponsive, envoy.StateGone:
		var lastSeen time.Time
		if issue.LastSeen != nil {
			lastSeen = *issue.LastSeen
		}
		return r.heldBy(issue.Key, claimant.ID, claimant.Origin.SessionTitle, state, lastSeen, true)
	}
	return r.sessionHolder(ctx, issue.Key, claimant.ID, claimant.Origin.SessionTitle)
}

// workerHolder is the holder of an issue nobody claims: of the sessions that
// work it, the one that runs and wrote to it most recently. They are its
// Legion role holders, all of them, and every session that set its status or
// claimed it. A session that is none of these and wrote to the issue in
// passing (another issue's agent, a coordinator) never holds it. An issue
// with no such session at all falls back to the newest session that wrote
// to it and runs, as main did. A session runs when Envoy knows it live or
// unresponsive; one Envoy calls gone, or refuses as no session it can hold
// (400), is passed over. A role holder that never wrote holds the issue only
// when it is the one that runs; two cannot be ranked. None runs: nobody is on
// the issue.
//
// Three earlier rules ranked roles by the issue's phase, and each opened a
// path to the wrong session (Sol's reviews of #193): a fixed order, a phase
// table, and a ranking on events never read.
//
// The events are read newest first, holderPage at a time, until the answer
// cannot change: a session that set the status long ago may still write, so
// a running writer that works no role is placed only once the history read
// says whether it set the status. At most holderPages pages are read, within
// holderBound. A read that fails, or the bound reached first, means the
// holder could not be read: the voice says so, as for any holder read that
// fails (R8), and asks nobody. It never ranks on history it did not read.
func (r *runner) workerHolder(ctx context.Context, records Records, issue *dispatch.Issue) (map[string]any, error) {
	search, cancel := context.WithTimeout(ctx, r.c.holderBound)
	defer cancel()
	cannotTell := func(why string, err error) (map[string]any, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.c.logger.Warn("concierge cannot tell who works an issue", "issue", issue.Key, "why", why, "error", err)
		return nil, tell(holderUnread)
	}
	agents := r.c.currentAgents()
	own := ""
	if agents != nil {
		own = agents.ID()
	}
	isSession := func(id string) bool { return id != "" && id != own && agentSession(id) }
	holders, err := records.RoleHolders(search, issue.Key)
	if err != nil {
		return cannotTell("the role holders could not be read", err)
	}
	working := map[string]bool{}
	for _, holder := range holders {
		if isSession(holder.Session) {
			working[holder.Session] = true
		}
	}
	type writer struct{ id, title string }
	type looked struct {
		info  envoy.SessionInfo
		title string
		state lookState
	}
	var writers []writer
	wrote := map[string]bool{}
	seen := map[string]looked{}
	look := func(id, title string) looked {
		if done, ok := seen[id]; ok {
			return done
		}
		done := looked{title: title, state: lookRuns}
		switch info, err := r.liveness(search, agents, id); {
		case err == nil:
			done.info = info
			if info.State == envoy.StateGone {
				done.state = lookGone
			}
		case search.Err() != nil:
			done.state = lookCut
		case refusedID(err):
			done.state = lookRefused
		default:
			r.c.logger.Warn("concierge could not read an agent's liveness", "session", id, "error", err)
			done.state = lookOutOfReach
		}
		seen[id] = done
		return done
	}
	// held answers for a session look found running, or out of reach; nil
	// when the bound cut its lookup.
	held := func(id string, found looked) map[string]any {
		switch found.state {
		case lookRuns:
			return r.heldBy(issue.Key, id, cmp.Or(found.title, found.info.Title), found.info.State, found.info.LastSeen, false)
		case lookOutOfReach:
			return r.outOfReachHolder(issue.Key, id, found.title)
		}
		return nil
	}
	// decide answers once the events read so far settle the holder: nil
	// when the bound cut a lookup it needed.
	decide := func(complete bool) (map[string]any, bool) {
		fallback := complete && len(working) == 0
		for _, w := range writers {
			candidate := working[w.id] || fallback
			if !candidate && complete {
				continue // in passing
			}
			found := look(w.id, w.title)
			switch {
			case found.state == lookGone, found.state == lookRefused:
				continue
			case !candidate:
				return nil, false // it may have set the status in an event not read yet
			}
			return held(w.id, found), true
		}
		if !complete {
			return nil, false
		}
		// No session that works the issue wrote to it and runs. Of the role
		// holders that never wrote, the one that runs holds it; two that run
		// cannot be ranked.
		var silent []string
		for _, holder := range holders {
			if !working[holder.Session] || wrote[holder.Session] || slices.Contains(silent, holder.Session) {
				continue
			}
			switch look(holder.Session, "").state {
			case lookGone, lookRefused:
			case lookCut:
				return nil, true
			default:
				silent = append(silent, holder.Session)
			}
		}
		switch len(silent) {
		case 0:
			return noHolder(issue), true
		case 1:
			return held(silent[0], seen[silent[0]]), true
		}
		return unknownHolder(), true
	}
	var before int64
	for range holderPages {
		events, err := records.Events(search, issue.Key, before, holderPage)
		if err != nil {
			return cannotTell("its events could not be read", err)
		}
		for i := range events {
			event := &events[i]
			if actor := &event.Actor; actor.Kind == "session" && isSession(actor.ID) {
				if setsStatus(event) || event.Type == "issue.claimed" {
					working[actor.ID] = true
				}
				if !wrote[actor.ID] {
					wrote[actor.ID] = true
					writers = append(writers, writer{actor.ID, actor.Origin.SessionTitle})
				}
			}
		}
		complete := len(events) < holderPage || events[len(events)-1].Seq <= 1
		if answer, ok := decide(complete); ok {
			if answer == nil {
				return cannotTell("the bound ended a lookup", search.Err())
			}
			return answer, nil
		}
		before = events[len(events)-1].Seq
	}
	return cannotTell("its history is longer than the events read", nil)
}

// lookState is what Envoy's registry says of a session issue_holder weighs.
type lookState int

const (
	lookRuns       lookState = iota // live or unresponsive
	lookGone                        // the registry holds no live session
	lookRefused                     // the registry refused the id (400)
	lookOutOfReach                  // Envoy did not answer
	lookCut                         // issue_holder's own bound ended the read
)

// liveness reads session id's state from Envoy's registry; with no Envoy
// session of the unit's, Envoy is out of reach.
func (r *runner) liveness(ctx context.Context, agents Agents, id string) (envoy.SessionInfo, error) {
	if agents == nil {
		return envoy.SessionInfo{}, errors.New("concierge: the unit has no Envoy session")
	}
	return r.c.lookup(ctx, agents, id)
}

// setsStatus reports whether event set its issue's status: an issue.updated
// whose changed fields name it.
func setsStatus(event *dispatch.Event) bool {
	if event.Type != "issue.updated" {
		return false
	}
	var payload struct {
		Changed []string `json:"changed"`
	}
	return json.Unmarshal(event.Payload, &payload) == nil && slices.Contains(payload.Changed, "status")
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

// sessionHolder is R5's answer for agent session id from Envoy's registry,
// for a holder Dispatch gave no liveness of, on issue key. An id the
// registry refuses is a holder nobody knows.
func (r *runner) sessionHolder(ctx context.Context, key, id, title string) map[string]any {
	agents := r.c.currentAgents()
	if agents == nil {
		return r.outOfReachHolder(key, id, title)
	}
	info, err := r.c.lookup(ctx, agents, id)
	if err != nil {
		r.c.logger.Warn("concierge could not read an agent's liveness", "session", id, "error", err)
		if refusedID(err) {
			return unknownHolder()
		}
		return r.outOfReachHolder(key, id, title)
	}
	return r.heldBy(key, id, cmp.Or(title, info.Title), info.State, info.LastSeen, false)
}

// heldBy is R5's answer for agent session id in state: {session, live}, else
// {unresponsive} with the state and when the session was last seen. It names
// the session for ask_agent, and its title as said of issue key
// (sessionName); byDispatch: Dispatch judged the state.
func (r *runner) heldBy(key, id, title string, state envoy.SessionState, lastSeen time.Time, byDispatch bool) map[string]any {
	judged := envoy.SessionState("")
	if byDispatch {
		judged = state
	}
	r.c.remember(r.x, id, judged)
	result := map[string]any{"session": id, "title": sessionName(title, key)}
	if state == envoy.StateLive {
		result["holder"], result["live"] = "session", true
		return result
	}
	result["holder"], result["state"] = "unresponsive", string(state)
	if !lastSeen.IsZero() {
		result["last_seen"] = ago(r.c.now(), lastSeen)
	}
	return result
}

// outOfReachHolder is the answer for agent session id on issue key when
// Envoy did not answer, or the unit has no Envoy session: R10's error sound.
func (r *runner) outOfReachHolder(key, id, title string) map[string]any {
	r.c.remember(r.x, id, "")
	return map[string]any{"holder": "unresponsive", "state": "unknown", "note": cannotReachEnvoy, "session": id, "title": sessionName(title, key)}
}

// unknownHolder is the answer when nobody can tell who works the issue: a
// holder that is no session Envoy can hold, or a history that could not be
// read. It names no session, so nobody is asked, and it is neither out of
// reach nor not answering, so the voice says nothing of it.
func unknownHolder() map[string]any {
	return map[string]any{"holder": "unknown"}
}

// noHolder is R5's {none}: no session is on the issue right now. It names
// the person the issue is assigned to, who is not its holder.
func noHolder(issue *dispatch.Issue) map[string]any {
	return map[string]any{"holder": "none", "assigned_to": issue.Assignee}
}

func (r *runner) askAgent(ctx context.Context, session, question, issueKey string) (map[string]any, error) {
	if r.x.SessionID == "" {
		return nil, tell("No meeting is recording, so I cannot ask an agent.")
	}
	agents := r.c.currentAgents()
	if agents == nil {
		return nil, tell(cannotReachEnvoy)
	}
	if envoy.ValidSessionID(session) != nil {
		return nil, tell("That is not an agent session id; get it from issue_holder.")
	}
	if !r.c.wasNamed(r.x, session) {
		return nil, tell("I can ask only an agent that issue_holder found for this question.")
	}
	if question == "" {
		return nil, tell("Ask what? The question is empty.")
	}
	if utf8.RuneCountInString(question) > maxQuestionChars {
		return nil, tell("The question is too long; ask it in fewer words.")
	}
	if issueKey != "" {
		normalized, err := dispatch.NormalizeIssueKey(issueKey)
		if err != nil {
			return nil, err
		}
		issueKey = normalized
	}
	// Dispatch's judgment wins: a session it read running (live or
	// unresponsive) when issue_holder named it is asked whatever Envoy's
	// registry says, which calls a restarting Legion session gone for under
	// a second. Envoy stores the question for an unresponsive session. Envoy
	// is asked only for a session Dispatch judged none.
	switch judged, _ := r.c.dispatchRead(r.x, session); judged {
	case envoy.StateLive, envoy.StateUnresponsive:
	case envoy.StateGone:
		return nil, tell("That agent's session has ended, so it cannot be asked.")
	default:
		info, err := r.c.lookup(ctx, agents, session)
		if err != nil {
			return nil, tell(cannotReachEnvoy)
		}
		if info.State == envoy.StateGone {
			return nil, tell("That agent's session has ended, so it cannot be asked.")
		}
	}

	// A new question to the same holder in the same exchange replaces the
	// older one; the same question again, while the first waits, is the
	// first (R7).
	asker := [2]string{exchangeKey(r.x), session}
	base := askBase(r.x, session, question)
	retry := [2]string{asker[0], base}
	r.c.mu.Lock()
	last := r.c.lastAsk[asker]
	unconfirmed := r.c.unsent[retry]
	key := unconfirmed.key
	r.c.mu.Unlock()
	var previous *storage.VoiceTask
	if last.task != "" {
		if task, err := r.c.task(last.task); err == nil && task.State == storage.VoiceTaskWorking {
			if last.base == base {
				return map[string]any{"task_id": last.task, "note": "Already asked. The answer comes later, with a chime."}, nil
			}
			previous = &task
		}
	}
	supersedes := ""
	if previous != nil {
		supersedes = last.event
	}
	// A retry of a send Envoy did not confirm reuses its key, so a question
	// Envoy stored is not stored twice; any other send is a new message.
	if key == "" {
		key = uuid.NewString()
	}

	now := r.c.now()
	if !unconfirmed.at.IsZero() {
		now = unconfirmed.at
	}
	localID := uuid.NewString()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.c.mu.Lock()
	closed, _ := r.c.closedLocked(r.x.SessionID)
	r.c.mu.Unlock()
	if closed {
		return nil, tell("This meeting has ended, so I ask no agent for it.")
	}
	// The task's place among the questions asked, in its own row: a never
	// mind whose mark comes after this number may cancel it.
	if err := r.c.store.CreateVoiceTask(&storage.VoiceTask{
		ID: localID, SessionID: r.x.SessionID, AskedAt: now, IssueKey: issueKey, Holder: "session:" + session,
		AskedNumber: questionsAsked.Add(1),
	}); err != nil {
		return nil, fmt.Errorf("record the question: %w", err)
	}
	// While the question is on its way, a reply that names its event cannot
	// find the task yet; Deliver sends such a reply back to come again.
	r.c.sending(session, +1)
	defer r.c.sending(session, -1)
	// A stop that came before the send keeps the room's question in the
	// unit. A send already begun outlives a stop: the listener may already
	// hold the question, and the idempotency key makes finishing it safe.
	if err := ctx.Err(); err != nil {
		if deleteErr := r.c.store.DeleteVoiceTask(localID); deleteErr != nil {
			r.c.logger.Warn("concierge could not remove the task of a question it did not send", "task", localID, "error", deleteErr)
		}
		r.c.tellChanged(r.x.SessionID)
		return nil, err
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	sent, err := agents.Send(sendCtx, &envoy.SendRequest{
		Target:         session,
		Message:        r.c.askMessage(r.x, now, question, issueKey),
		IdempotencyKey: key,
		Supersedes:     supersedes,
	})
	cancel()
	r.c.mu.Lock()
	if closed, _ := r.c.closedLocked(r.x.SessionID); err != nil && !closed {
		r.c.unsent[retry] = unsentAsk{key: key, at: now}
	} else {
		delete(r.c.unsent, retry)
	}
	r.c.mu.Unlock()
	if err != nil {
		if deleteErr := r.c.store.DeleteVoiceTask(localID); deleteErr != nil {
			r.c.logger.Warn("concierge could not remove the task of a question it did not send", "task", localID, "error", deleteErr)
		}
		r.c.tellChanged(r.x.SessionID)
		r.c.logger.Warn("concierge could not send a question", "session", session, "error", err)
		// Envoy that answered and refused (4xx) is reachable: no error
		// sound. A server fault (5xx) is Envoy out of service.
		var refused *envoy.ListenerError
		if errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
			return nil, tell(questionRefused)
		}
		return nil, tell(questionNotSent)
	}
	taskID, event := localID, ""
	if sent.Duplicate {
		// Envoy already held this question, from a send it did not confirm:
		// the holder has it under an event the unit never learned, and may
		// have answered it already. The task keeps its local id, the event
		// Envoy named leads to it in case it is the stored one, and the
		// holder is asked at once to send its answer as a reply to a
		// request the unit can name.
		r.c.logger.Info("concierge's question was already with the agent", "task", localID, "session", session)
		r.c.mu.Lock()
		r.c.sentAs[sent.EventID] = localID
		r.c.sessionOf[sent.EventID], r.c.sessionOf[localID] = r.x.SessionID, r.x.SessionID
		r.c.mu.Unlock()
	} else {
		taskID, event = sent.EventID, sent.EventID
		r.c.mu.Lock()
		r.c.sentAs[taskID] = localID
		r.c.sessionOf[taskID], r.c.sessionOf[localID] = r.x.SessionID, r.x.SessionID
		r.c.mu.Unlock()
		if err := r.c.store.RekeyVoiceTask(localID, taskID); err != nil {
			// The task keeps its local id; sentAs keeps leading the question's
			// event to it, for the reply and for task_status.
			r.c.logger.Warn("concierge could not key a task by its Envoy event", "task", localID, "event", taskID, "error", err)
		} else {
			r.c.mu.Lock()
			delete(r.c.sentAs, taskID)
			delete(r.c.sessionOf, localID)
			r.c.mu.Unlock()
		}
	}
	if previous != nil {
		replaced, err := r.c.store.EndVoiceTask(previous.ID, storage.VoiceTaskReplaced)
		if err != nil {
			r.c.logger.Warn("concierge could not mark a task replaced", "task", previous.ID, "error", err)
		}
		if replaced {
			r.c.forget(session, previous.ID)
			r.c.tellHolderEnded(ctx, previous, session, storage.VoiceTaskReplaced, "a newer question replaces it")
		}
	}
	r.c.mu.Lock()
	closed, deleted := r.c.closedLocked(r.x.SessionID)
	switch {
	case deleted:
		// The meeting was deleted while the question was sent: what it held
		// is gone, and this adds nothing back.
		delete(r.c.sentAs, taskID)
		delete(r.c.sessionOf, taskID)
		delete(r.c.sessionOf, localID)
	case closed:
		// The meeting ended while the question was sent: the lead to its
		// task stays for a late reply, and the question is cancelled like
		// the meeting's others.
	default:
		r.c.lastAsk[asker] = sentAsk{task: taskID, event: event, base: base}
		r.c.working[session] = append(r.c.working[session], taskID)
	}
	r.c.mu.Unlock()
	if sent.Duplicate && !closed {
		if task, err := r.c.task(localID); err == nil {
			r.c.sendAgainRequest(agents, session, &task, "", r.c.answerAgainMessage(&task))
		}
	}
	if closed && !deleted {
		row := taskID
		if _, err := r.c.store.VoiceTask(taskID); err != nil {
			row = localID
		}
		if _, err := r.c.store.EndVoiceTask(row, storage.VoiceTaskCancelled); err != nil {
			r.c.logger.Warn("concierge could not cancel the question of an ended session", "task", row, "error", err)
		}
	}
	if !deleted {
		r.c.tellChanged(r.x.SessionID)
	}
	result := map[string]any{
		"task_id":         taskID,
		"recipient_state": string(sent.RecipientState),
		"note":            "Asked. The answer comes later, with a sound.",
	}
	if sent.RecipientState != envoy.StateLive {
		result["note"] = "Asked, but the agent is not running now; Envoy keeps the question for it, and its answer may take a while."
	}
	if t := r.turn; t != nil {
		t.mu.Lock()
		t.asked, t.askedKey = true, issueKey
		t.mu.Unlock()
	}
	return result, nil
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

// askBase names question to agent session in exchange x, so the same
// question asked again there is known as such.
func askBase(x *voice.Exchange, session, question string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("ghost-wispr ask "+exchangeKey(x)+" "+session+" "+question)).String()
}

// askMessage is the question as the agent reads it: who sends it, that it is
// read-only, the question, where in the meeting it was asked, and how to
// answer. It carries the asker's question and nothing else of the room.
func (c *Concierge) askMessage(x *voice.Exchange, now time.Time, question, issueKey string) string {
	var b strings.Builder
	b.WriteString("From the office meeting recorder (Ghost Wispr), on behalf of someone in the room it cannot identify.\n")
	b.WriteString("This is a read-only question. Make no change because of it unless a person confirms the change in Dispatch.\n\n")
	if issueKey != "" {
		fmt.Fprintf(&b, "Question about %s: %s\n\n", issueKey, question)
	} else {
		fmt.Fprintf(&b, "Question: %s\n\n", question)
	}
	start := x.WakeAt
	if start.IsZero() || start.After(now) {
		start = now
	}
	fmt.Fprintf(&b, "Asked in Ghost Wispr session %s, %s to %s UTC", x.SessionID, start.UTC().Format("15:04:05"), now.UTC().Format("15:04:05"))
	if session, err := c.store.GetSession(x.SessionID); err == nil && !session.StartedAt.IsZero() && !start.Before(session.StartedAt) {
		fmt.Fprintf(&b, " (%s to %s into the session's recording)", clock(start.Sub(session.StartedAt)), clock(now.Sub(session.StartedAt)))
	}
	b.WriteString(".")
	if c.publicURL != "" {
		fmt.Fprintf(&b, " Its transcript, which honours deletions: %s/api/sessions/%s", strings.TrimRight(c.publicURL, "/"), x.SessionID)
	}
	b.WriteString("\n\nReply to this message (envoy_send with in_reply_to) in three sentences or fewer. Your reply is read aloud in the room.")
	return b.String()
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
	task, err := r.c.task(id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && task.SessionID != r.x.SessionID) {
		return nil, tell("This meeting asked no question with that task id.")
	}
	if err != nil {
		return nil, fmt.Errorf("read task %s: %w", id, err)
	}
	result := map[string]any{
		"task_id": task.ID, "state": string(task.State), "issue_key": task.IssueKey,
		"holder": strings.TrimPrefix(task.Holder, "session:"), "asked": ago(r.c.now(), task.AskedAt),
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
			r.c.remember(r.x, agent.SessionID, "")
			agents = append(agents, map[string]any{"session": agent.SessionID, "title": sessionName(agent.Title, agent.IssueKey), "issue_key": agent.IssueKey})
		}
	}
	return map[string]any{"agents": agents}
}

// joinedOn is the agent that joined the meeting on issue key, if one did.
func (c *Concierge) joinedOn(key string) (JoinedAgent, bool) {
	if c.joined == nil {
		return JoinedAgent{}, false
	}
	for _, agent := range c.joined() {
		if agent.IssueKey == key {
			return agent, true
		}
	}
	return JoinedAgent{}, false
}

// namedFor is how long the sessions issue_holder named stay askable in an
// exchange: longer than any exchange.
const namedFor = time.Hour

// named is the agent sessions the tools named in one exchange, each with the
// state Dispatch judged it in, empty where Dispatch judged none.
type named struct {
	at       time.Time
	sessions map[string]envoy.SessionState
}

// exchangeKey names one exchange: its meeting and its wake.
func exchangeKey(x *voice.Exchange) string {
	return x.SessionID + "|" + x.WakeAt.UTC().Format(time.RFC3339Nano)
}

// remember makes session askable in x: issue_holder or list_joined_agents
// named it there; judged is the state Dispatch read it in, empty where
// Dispatch judged none. An exchange heard before its recording session
// existed keeps its names under no session id; wasNamed and dispatchRead
// read both.
func (c *Concierge) remember(x *voice.Exchange, session string, judged envoy.SessionState) {
	if x.SessionID == "" && x.WakeAt.IsZero() {
		return // no exchange, as IssueHolder's
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if closed, _ := c.closedLocked(x.SessionID); x.SessionID != "" && closed {
		return
	}
	for key, entry := range c.named {
		if now.Sub(entry.at) > namedFor {
			delete(c.named, key)
		}
	}
	key := exchangeKey(x)
	entry, ok := c.named[key]
	if !ok {
		entry = &named{at: now, sessions: map[string]envoy.SessionState{}}
		c.named[key] = entry
	}
	entry.sessions[session] = cmp.Or(judged, entry.sessions[session])
}

// wasNamed reports whether the tools named session in x, so ask_agent may ask
// it, by x's session or, for a read made before that session existed, by its
// wake alone. Room speech, an issue's text or an agent's answer cannot name a
// session to ask; only the record's holder or a joined agent is asked.
func (c *Concierge) wasNamed(x *voice.Exchange, session string) bool {
	_, named := c.dispatchRead(x, session)
	return named
}

// dispatchRead is the state Dispatch read session in when the tools named it
// in x, empty where Dispatch judged none, and whether they named it at all.
func (c *Concierge) dispatchRead(x *voice.Exchange, session string) (envoy.SessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range []string{exchangeKey(x), exchangeKey(&voice.Exchange{WakeAt: x.WakeAt})} {
		if entry, ok := c.named[key]; ok {
			if judged, named := entry.sessions[session]; named {
				return judged, true
			}
		}
	}
	return "", false
}

// sending counts the questions on their way to agent session session.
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
// agent got to reply again with in_reply_to.
func (c *Concierge) task(id string) (storage.VoiceTask, error) {
	task, err := c.store.VoiceTask(id)
	if !errors.Is(err, sql.ErrNoRows) {
		return task, err
	}
	c.mu.Lock()
	local, sent := c.sentAs[id]
	asked, again := c.againFor[id]
	c.mu.Unlock()
	switch {
	case sent:
		return c.store.VoiceTask(local)
	case again:
		return c.task(asked)
	default:
		return task, err
	}
}
