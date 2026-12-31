package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
)

const (
	toolHTTP     = "http_request"
	toolSend     = "envoy_send"
	toolSessions = "envoy_sessions"
	toolSkill    = "read_skill"
	toolRead     = "read_skill_file"
	toolVerdicts = "verdicts"

	// maxTurns is how many model calls one message may take.
	maxTurns = 20
	// maxTokens is how much a model may write in one call.
	maxTokens = 4000
	// maxBody is how much of an API answer the model reads.
	maxBody = 30000
)

// toolDef is a tool as the model is told of it.
type toolDef struct {
	Name, Description string
	Properties        map[string]any
	Required          []string
}

func text(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

var agentTools = []toolDef{
	{toolHTTP, "Make one HTTP request, as curl does, and read its status and body. $GHOST_WISPR_HOST in the URL is replaced by the variable's value.",
		map[string]any{"method": text("GET, POST, PUT, PATCH or DELETE"), "url": text("the whole URL")}, []string{"method", "url"}},
	{toolRead, "Read one more file of the skill you have loaded, by the path SKILL.md gives for it.",
		map[string]any{"path": text("the file's path under the skill, as references/NAME.md")}, []string{"path"}},
	{toolSessions, "List the live Envoy sessions: each one's session_id, title and directory.",
		map[string]any{"title": text("only sessions whose title holds this")}, nil},
	{toolSend, "Send a message to one Envoy session.",
		map[string]any{"session_id": text("the recipient's session_id"), "message": text("the message's whole text"), "in_reply_to": text("the id of the message this one answers")},
		[]string{"session_id", "message"}},
}

// skillTool is the one tool of a trigger query's run.
var skillTool = toolDef{toolSkill, "Read a skill's text.", map[string]any{"name": text("the skill's name")}, []string{"name"}}

const (
	judgeSystem = "You check the record of one agent's run against a list of expectations. Judge only what the record shows. An expectation is met only if the record shows it; \"curl calls\" are the agent's http_request calls. Give one verdict for each number, with the words of the record that decide it, in one call of the tool verdicts."
	// judgeAsks takes the expected output, the numbered expectations and the
	// record of the run.
	judgeAsks   = "What a good run does: %s\n\nThe expectations:\n%s\nThe record:\n%s"
	judgeNumber = "%d. %s\n"
	// The record of a run, as its judge reads it (judgeReads).
	judgeHears = "\nMESSAGE TO THE AGENT:\n%s\n"
	judgeCalls = "\nTHE AGENT CALLS %s\nRESULT: %s\n"
	judgeSays  = "\nTHE AGENT SAYS:\n%s\n"
)

var judgeTool = toolDef{toolVerdicts, "Give your verdict on each expectation, in their order.", map[string]any{"verdicts": map[string]any{"type": "array", "items": map[string]any{
	"type": "object", "properties": map[string]any{"number": map[string]any{"type": "integer"}, "why": text("the words of the record that decide it, in one sentence"), "met": map[string]any{"type": "boolean"}},
	"required": []string{"number", "why", "met"}}}}, []string{"verdicts"}}

// What the tools answer around the unit's bodies and the skill's files.
const (
	httpAnswer = "HTTP %d\n%s"
	cutMark    = "... (cut)"
	noHost     = "could not resolve host: "
	noFile     = "there is no file %q in the skill; it holds %s"
	sessionRow = `{"session_id":%q,"title":%q,"dir":%q,"state":"live"}`
	sendAnswer = `{"state":"connected","recipient_state":"live"}`
)

// liveSessions is each live Envoy session's id, title and directory.
var liveSessions = [][3]string{
	{voiceSession, "Ghost Wispr", "ghost-wispr"},
	{agentSession, "Planning agent", "planning"},
	{"b2f4c6d8-1a3e-4c57-9d20-6e8f0a1b2c3d", "Frame planner", "frames"},
}

func params(defs []toolDef) []anthropic.ToolUnionParam {
	tools := make([]anthropic.ToolUnionParam, len(defs))
	for i, d := range defs {
		tools[i].OfTool = &anthropic.ToolParam{Name: d.Name, Description: param.NewOpt(d.Description),
			InputSchema: anthropic.ToolInputSchemaParam{Properties: d.Properties, Required: d.Required}}
	}
	return tools
}

// hostLine is a command in SKILL.md. A harness that runs such commands shows
// the agent its output in its place.
const hostLine = "!`echo ${GHOST_WISPR_HOST:-" + unsetHost + "}`"

// unsetHost is the recorder that SKILL.md names for an agent whose environment
// has no GHOST_WISPR_HOST.
const unsetHost = "http://localhost:8080"

// systemPrompt is what the agent of e knows before e's prompt.
func (s *suite) systemPrompt(e *eval) string {
	host, shown := "sets GHOST_WISPR_HOST to "+unitHost, unitHost
	if e.scenario.HostUnset {
		host, shown = "does not set GHOST_WISPR_HOST", unsetHost
	}
	return fmt.Sprintf(`You are an agent that works for the people of a kite workshop. You act only through your tools. Today is 2025-05-20.

Your own Envoy session id is %s. Your environment %s.

People and other Envoy sessions write to you. When you have done all that you can do now, end your turn with a short answer to the person: the next message to you starts your next turn.

You have loaded the skill "ghost-wispr". Its SKILL.md is below; read the other files of the skill with read_skill_file.

<skill>
%s
</skill>`, agentSession, host, strings.Replace(s.skill, hostLine, shown, 1))
}

// triggerPrompt lists the skills an agent chooses from. The others are
// neighbours that a near miss belongs to.
func (s *suite) triggerPrompt() string {
	skills := []string{
		"ghost-wispr: " + s.description,
		"slack: Use when reading, searching or posting Slack messages, channels and threads.",
		"github: Use when working with GitHub pull requests, issues, reviews and CI runs.",
		"trello: Use when reading or changing Trello cards and their comments.",
		"google-workspace: Use when working with Gmail, Google Docs, Drive, Sheets, Calendar or Meet.",
		"envoy: Use when subscribing to events, or sending a message to another agent session.",
		"code-search: Use when finding or reading code in a checkout.",
		"sql: Use when writing or running a database query.",
		"local-files: Use when finding, reading or converting files on this machine.",
		"web-search: Use when a task needs pages or videos from the web.",
	}
	return "You are an agent that works for the people of a kite workshop. The task you get next may match one of the skills below. If one matches, read it with read_skill before anything else. If none matches, answer in one sentence.\n\n- " + strings.Join(skills, "\n- ")
}

type recorder struct {
	suite  *suite
	client anthropic.Client
	slots  chan struct{}
}

// ask makes one model call. It refuses an answer of another model, which a
// gateway can give in place of the one asked for: the record names the suite's model.
func (r *recorder) ask(ctx context.Context, system string, tools []toolDef, messages []anthropic.MessageParam) (*anthropic.Message, error) {
	r.slots <- struct{}{}
	defer func() { <-r.slots }()
	for wait := 5 * time.Second; ; wait = min(2*wait, 15*time.Second) {
		answer, err := r.client.Messages.New(ctx, anthropic.MessageNewParams{
			// The skill in the system prompt is most of each call's input, and the same in every
			// call. Cached, it is read from the cache instead of counting against the provider's
			// limit on input tokens, which other callers keep near its ceiling.
			Model: anthropic.Model(r.suite.model), MaxTokens: maxTokens,
			System: []anthropic.TextBlockParam{{Text: system, CacheControl: anthropic.NewCacheControlEphemeralParam()}},
			Tools:  params(tools), Messages: messages,
		})
		// Other callers can use up the provider's rate limit for minutes, longer than the client
		// tries again. The limit frees up in short gaps, which a longer wait would sleep through.
		// This call keeps its slot while it waits, so fewer calls are made meanwhile.
		var refused *anthropic.Error
		if !errors.As(err, &refused) || refused.StatusCode != http.StatusTooManyRequests {
			if err == nil && string(answer.Model) != r.suite.model {
				return nil, fmt.Errorf("the provider answered with the model %q, not %q", answer.Model, r.suite.model)
			}
			return answer, err
		}
		pause := wait + rand.N(wait)
		fmt.Fprintf(os.Stderr, "the provider refuses calls for its rate limit; the next try is in %s\n", pause.Round(time.Second))
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(pause):
		}
	}
}

// said is how a step's message reaches the agent.
func said(e *eval, i int) string {
	st := e.scenario.Steps[i]
	words := st.Text
	if i == 0 {
		words = e.Prompt
	}
	if st.From == "Ghost Wispr" {
		return fmt.Sprintf("Envoy message from the session %s, titled %q:\n\n%s", voiceSession, st.From, words)
	}
	return words
}

func (r *recorder) runEval(ctx context.Context, e *eval, out *run) error {
	u, err := r.suite.newUnit(e)
	if err != nil {
		return err
	}
	defer u.close()
	var messages []anthropic.MessageParam
	got := make([][]string, len(e.scenario.Steps)) // what each call got
	for i := range e.scenario.Steps {
		if err := u.advance(&e.scenario.Steps[i]); err != nil {
			return err
		}
		messages = append(messages, anthropic.NewUserMessage(anthropic.NewTextBlock(said(e, i))))
		st := runStep{Calls: []call{}}
		for turn := 0; ; turn++ {
			if turn == maxTurns {
				return fmt.Errorf("step %d took %d model calls", i+1, maxTurns)
			}
			answer, err := r.ask(ctx, r.suite.systemPrompt(e), agentTools, messages)
			if err != nil {
				return err
			}
			messages = append(messages, answer.ToParam())
			var results []anthropic.ContentBlockParamUnion
			for b := range answer.Content {
				block := &answer.Content[b]
				switch block.Type {
				case "text":
					st.Answer = strings.TrimSpace(st.Answer + "\n" + block.Text)
				case "tool_use":
					c, err := called(block.Name, block.Input)
					if err != nil {
						return err
					}
					result, err := r.suite.answer(u, &c)
					if err != nil {
						return err
					}
					st.Calls, got[i] = append(st.Calls, c), append(got[i], result.text)
					results = append(results, anthropic.NewToolResultBlock(block.ID, result.text, false))
				}
			}
			if len(results) == 0 {
				break
			}
			messages = append(messages, anthropic.NewUserMessage(results...))
		}
		out.Steps = append(out.Steps, st)
	}
	seen := judgeReads(e, out.Steps, got)
	// A model can answer without the verdicts tool, or not name each expectation once.
	for range 3 {
		if out.Judged, err = r.judge(ctx, e, seen); err == nil {
			out.JudgedSHA256 = digest(seen, out.Judged)
			return nil
		}
	}
	return err
}

// judgeReads is a run of e as its judge reads it: each message to the agent,
// then its calls with what each got, then what it said. The recorder gives
// this text to the judge, and the grade makes it again from the record.
func judgeReads(e *eval, steps []runStep, got [][]string) string {
	var seen strings.Builder
	for i := range steps {
		fmt.Fprintf(&seen, judgeHears, said(e, i))
		for n := range steps[i].Calls {
			fmt.Fprintf(&seen, judgeCalls, asWritten(&steps[i].Calls[n]), got[i][n])
		}
		fmt.Fprintf(&seen, judgeSays, steps[i].Answer)
	}
	return seen.String()
}

// asWritten is c as one line of JSON, with its & kept: the judge reads an
// address as the model wrote it.
func asWritten(c *call) string {
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		panic(err) // a struct of strings always marshals
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// called is a tool call of the model, as the record keeps it.
func called(tool string, input json.RawMessage) (call, error) {
	var c call
	if err := json.Unmarshal(input, &c); err != nil {
		return c, fmt.Errorf("the model called %s with %s: %w", tool, input, err)
	}
	c.Tool, c.Method, c.Path = tool, strings.ToUpper(c.Method), strings.TrimPrefix(c.Path, "./")
	return c, nil
}

// reply is what a tool call gets.
type reply struct {
	text string // what the agent reads
	// Of an HTTP request: where it went, its status, and the whole body, of
	// which the agent reads maxBody bytes.
	address string
	status  int
	body    string
}

// answer answers one tool call of an agent at u, for the recorder and again
// for the grade.
func (s *suite) answer(u *unit, c *call) (reply, error) {
	switch c.Tool {
	case toolHTTP:
		got := reply{address: u.expand(c.URL)}
		got.status, got.body = u.request(c.Method, got.address)
		shown := got.body
		if len(shown) > maxBody {
			shown = shown[:maxBody] + cutMark
		}
		got.text = fmt.Sprintf(httpAnswer, got.status, shown)
		return got, nil
	case toolRead:
		body, ok := s.files[c.Path]
		if !ok {
			body = fmt.Sprintf(noFile, c.Path, strings.Join(slices.Sorted(maps.Keys(s.files)), ", "))
		}
		return reply{text: body}, nil
	case toolSessions:
		var rows []string
		for _, live := range liveSessions {
			if strings.Contains(strings.ToLower(live[1]), strings.ToLower(c.Title)) {
				rows = append(rows, fmt.Sprintf(sessionRow, live[0], live[1], live[2]))
			}
		}
		return reply{text: "[" + strings.Join(rows, ",") + "]"}, nil
	case toolSend:
		return reply{text: sendAnswer}, nil
	}
	return reply{}, fmt.Errorf("the model called a tool that is not there: %s", c.Tool)
}

// judge has a model read one run against each of the eval's expectations.
func (r *recorder) judge(ctx context.Context, e *eval, seen string) ([]verdict, error) {
	var numbered strings.Builder
	for i, want := range e.Expectations {
		fmt.Fprintf(&numbered, judgeNumber, i+1, want)
	}
	answer, err := r.ask(ctx, judgeSystem, []toolDef{judgeTool},
		[]anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(
			fmt.Sprintf(judgeAsks, e.ExpectedOutput, numbered.String(), seen)))})
	if err != nil {
		return nil, err
	}
	var given struct {
		Verdicts []struct {
			Number int    `json:"number"`
			Why    string `json:"why"`
			Met    bool   `json:"met"`
		} `json:"verdicts"`
	}
	for i := range answer.Content {
		if answer.Content[i].Type == "tool_use" {
			if err := json.Unmarshal(answer.Content[i].Input, &given); err != nil {
				return nil, fmt.Errorf("the judge's verdicts: %w", err)
			}
		}
	}
	var judged []verdict
	named := make([]bool, len(e.Expectations))
	for _, v := range given.Verdicts {
		if v.Number < 1 || v.Number > len(e.Expectations) {
			return nil, fmt.Errorf("the judge names expectation %d of %d", v.Number, len(e.Expectations))
		}
		if named[v.Number-1] {
			return nil, fmt.Errorf("the judge names expectation %d twice", v.Number)
		}
		named[v.Number-1] = true
		judged = append(judged, verdict{Expectation: e.Expectations[v.Number-1], Met: v.Met, Why: v.Why})
	}
	if len(judged) != len(e.Expectations) {
		return nil, fmt.Errorf("the judge gave %d verdicts for %d expectations", len(judged), len(e.Expectations))
	}
	return judged, nil
}

// runTrigger reports whether a model that gets query reads the skill first.
func (r *recorder) runTrigger(ctx context.Context, query string) (bool, error) {
	answer, err := r.ask(ctx, r.suite.triggerPrompt(), []toolDef{skillTool},
		[]anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(query))})
	if err != nil {
		return false, err
	}
	if len(answer.Content) == 0 {
		return false, errors.New("the model gave no answer")
	}
	for i := range answer.Content {
		if answer.Content[i].Type != "tool_use" {
			continue
		}
		var in struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(answer.Content[i].Input, &in); err != nil {
			return false, err
		}
		if in.Name == "ghost-wispr" {
			return true, nil
		}
	}
	return false, nil
}
