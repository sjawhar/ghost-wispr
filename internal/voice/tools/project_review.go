package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// projectReviewTimeout bounds one review: a filing the room waits for.
const projectReviewTimeout = 15 * time.Second

// ProjectQuestion is a filing the voice is about to make, for a separate model
// to review: did the room name this project?
type ProjectQuestion struct {
	// Room is what the room said in the exchange, from the wake word on.
	Room string `json:"room"`
	// Projects are Dispatch's current project keys.
	Projects []string `json:"projects"`
	Chosen   string   `json:"chosen"`
	Title    string   `json:"title"`
}

// projectReviewPrompt is chosen by measurement, with gpt-6-luna at medium
// reasoning effort, over filings with and without a named project. It gives
// its examples in words that are no project's key.
const projectReviewPrompt = `You check one claim before a meeting's voice assistant files an issue: that the room said the issue goes in the project the assistant chose. You get what the room said, as a speech recognizer wrote it, the keys of all projects, the key the assistant chose, and the issue's title.

First find the words that say where the issue goes. They are one of these, here with the key GARDEN:
- a place given for the issue: "file an issue in garden: ...", "for the garden project", "in Garden's project" (also when Garden is a person), "in the garden team's project", "log it under garden", "put it on the garden board", "put it in garden", "it belongs in garden", "a bug against garden", "add a bug to garden", "a sub-issue of GARDEN-4";
- the kind of issue: "a garden issue", "a garden ticket", "garden bug, title ...", "create a garden bug called ...";
- an answer to the question which project, also as a short last sentence after the request: "garden", "the garden one", "file an issue: the gate sticks. Garden."
The recognizer drops pauses and colons, so the title can follow the place at once, and the title you are given shows where the place ends: with the title "room heater leaks", "file an issue in garden room heater leaks" gives garden as the place, not a garden room. But words right after a colon are the title and never the place, whatever title you are given: "make a bug: garden lamps flicker" gives none.

They name the chosen project if they are its key or another form of the same word: longer, shorter, plural, or spelled as it sounds, such as gardening, gardens or gard, or "g r d n" for GRDN. If they fit another project's key better, they name that project and not the chosen one.

They do not name it, and named is false, when
- the word is only in what the issue is about: "file an issue: the garden gate sticks", "add a bug: gardening takes too long", "open a ticket: garden lamps flicker";
- the word is part of the name of something that is no project: a person ("for Garden"), a room, a corner, a desk or another place ("in the garden library"), a meeting, a team, a machine, a page or a channel;
- the place is a different word, even one that has to do with the project ("in repairs", "in horticulture"), or another project;
- the key is only in another issue that this one is compared with ("like GARDEN-4").

Put into evidence the room's own words that say where the issue goes, or nothing if it said none. Put into kind what those words name: "project" when they say only where the issue is filed, and otherwise "person", "place", "thing", "meeting", "team", "subject" or "none". With the key GARDEN, "in garden" and "on the garden board" name a project, "on the garden shelf" a place, and "for Garden" a person if Garden is a person's first name. Then set named: true only if kind is project and that project is the chosen one. When in doubt, set named to false.`

// ReviewProject asks client whether the room named the project q's filing
// chose. An answer it cannot read is an error, never a yes.
func ReviewProject(ctx context.Context, client llm.Client, q *ProjectQuestion) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, projectReviewTimeout)
	defer cancel()
	question, err := json.Marshal(q)
	if err != nil {
		return false, fmt.Errorf("the project review's question: %w", err)
	}
	// The model writes the room's words, then what kind of thing they name, and
	// only then its verdict: the properties go out in the order of their names.
	raw, err := client.CompleteJSON(ctx, []llm.Message{{Role: "system", Content: projectReviewPrompt}, {Role: "user", Content: string(question)}},
		llm.JSONSchema(map[string]string{"evidence": "string", "kind": "string", "named": "boolean"}))
	if err != nil {
		return false, err
	}
	var answer struct {
		Kind  string `json:"kind"`
		Named *bool  `json:"named"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return false, fmt.Errorf("the project review's answer: %w", err)
	}
	if answer.Named == nil {
		return false, errors.New("the project review's answer has no verdict")
	}
	return *answer.Named && answer.Kind == "project", nil
}

// reviewProject has a separate model say whether the room named the project of
// c's filing, before c is admitted. A no is a refusal, so the voice asks the
// room; the recorder's words can come after the call they led to, so a no is
// reviewed once more when more came meanwhile. With no answer nothing is filed;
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
	key, keys, found := s.projectOf(args.Project)
	if !found || strings.TrimSpace(key) == "" || title == "" {
		return passes
	}
	if s.actConfig.NamesProject == nil {
		return errorResult(errors.New("nothing was filed: no model is set to check that the room named this project"))
	}
	room := c.Heard
	for again := false; ; again = true {
		named, err := s.actConfig.NamesProject(ctx, &ProjectQuestion{Room: room, Projects: keys, Chosen: key, Title: title})
		if err != nil {
			if ctx.Err() == nil {
				s.logError("voice: review the project of an issue", "", err)
			}
			return resultFromError("the project review", errors.New("nothing was filed: the model that checks whether the room named this project gave no answer"))
		}
		if named {
			return passes
		}
		now := room
		if c.HeardNow != nil {
			now = c.HeardNow()
		}
		if again || now == room {
			return refusedResult("The room did not name that project. Ask the room which project they mean.")
		}
		room = now
	}
}
