package summary

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/retry"
)

// OrganizerItem is one item the organizer's ask listed: its number in the
// ask, its text, and its owner when that owner is outside Theorem ("" for
// an item nobody took).
type OrganizerItem struct {
	Number int
	Text   string
	Owner  string
}

// OrganizerReply is the organizer's answer to the ask listing a meeting's
// action items nobody at Theorem took: the organizer's name (whom "me"
// names), when the organizer answered, in the office's time zone (from
// which a relative date is read), the items the ask listed, the options the
// answer selected and its text.
type OrganizerReply struct {
	Organizer string
	Today     time.Time
	Items     []OrganizerItem
	Selected  []string
	Text      string
}

// Assignment is the person the organizer's reply gives item Number, as the
// reply names them, and the date it gives for the item, YYYY-MM-DD, or ""
// when it gives none.
type Assignment struct {
	Number int
	Person string
	Due    string
}

// ReadOrganizerReply asks the summarization model (summarization.model)
// whom, and by when, the organizer's reply r gives each item its ask
// listed: one Assignment for each item the reply gives a person for, "me"
// being the organizer. An assignment to an item the ask did not list, with
// no person, or to an item already assigned is dropped, and a date that is
// no YYYY-MM-DD day is "". A reply with no words asks the model nothing.
// An answer that does not parse is asked again. Nothing of the reply is
// logged or returned in an error: it can hold the meeting's words.
func (s *Summarizer) ReadOrganizerReply(ctx context.Context, r *OrganizerReply) (assignments []Assignment, err error) {
	if strings.TrimSpace(r.Text) == "" && len(r.Selected) == 0 {
		return nil, nil
	}
	defer func() {
		if s.OnResult != nil {
			s.OnResult(err)
		}
	}()
	provider, modelName, err := config.ParseModelRef(s.cfg.Model)
	if err != nil {
		return nil, err
	}
	client, err := s.factory(provider, modelName)
	if err != nil {
		return nil, fmt.Errorf("create llm client: %w", err)
	}
	logger := logging.WithModule(logging.FromContext(ctx, nil), "summary")
	messages := buildOrganizerReplyMessages(r)
	err = retry.Do(ctx, func() error {
		var raw json.RawMessage
		callErr := withCallTimeout(ctx, s.callTimeout, func(ctx context.Context) (err error) {
			raw, err = client.CompleteJSON(ctx, messages, organizerReplySchema())
			return err
		})
		if callErr != nil {
			if isContextOverflow(callErr) {
				return backoff.Permanent(callErr)
			}
			return callErr
		}
		var answer organizerReplyAnswer
		if err := json.Unmarshal(raw, &answer); err != nil {
			logger.Warn("the model's reading of an organizer's reply does not parse; asking again", "answer_bytes", len(raw))
			return errBrokenJSONAnswer
		}
		assignments = answer.assignments(r)
		return nil
	}, retry.DefaultMaxRetries)
	if err != nil {
		return nil, fmt.Errorf("reading an organizer's reply failed after retries: %w", err)
	}
	return assignments, nil
}

// organizerReplyAnswer is the model's answer in organizerReplySchema.
type organizerReplyAnswer struct {
	Assignments []struct {
		Number int    `json:"number"`
		Person string `json:"person"`
		Due    string `json:"due"`
	} `json:"assignments"`
}

// assignments is the answer's assignments that r's ask allows (see
// ReadOrganizerReply), in the answer's order.
func (a *organizerReplyAnswer) assignments(r *OrganizerReply) []Assignment {
	listed := make(map[int]bool, len(r.Items))
	for _, it := range r.Items {
		listed[it.Number] = true
	}
	assigned := map[int]bool{}
	var out []Assignment
	for _, got := range a.Assignments {
		person := strings.TrimSpace(got.Person)
		if strings.EqualFold(person, "me") || strings.EqualFold(person, "I") || strings.EqualFold(person, "myself") {
			person = strings.TrimSpace(r.Organizer)
		}
		if !listed[got.Number] || person == "" || assigned[got.Number] {
			continue
		}
		assigned[got.Number] = true
		due := strings.TrimSpace(got.Due)
		if _, err := time.Parse(time.DateOnly, due); err != nil {
			due = ""
		}
		out = append(out, Assignment{Number: got.Number, Person: person, Due: due})
	}
	return out
}

// buildOrganizerReplyMessages is the prompt of an organizer's reply: the
// rules of reading it, then the day, the organizer, the items the ask
// listed as it numbered them, and the reply.
func buildOrganizerReplyMessages(r *OrganizerReply) []llm.Message {
	system := strings.Join([]string{
		"You read an organizer's reply to Ghost Wispr's ask about the action items of a meeting that nobody at Theorem took. The ask listed the items by number and asked who at Theorem takes each, and by when.",
		"",
		"Rules:",
		"- assignments: one for each listed item the reply gives a person for, by the item's number. Leave out an item the reply gives nobody for.",
		"- person: the person as the reply names them. When the organizer means themself (\"me\", \"I\"), write the organizer's name.",
		"- due: the date the reply gives for that item, as YYYY-MM-DD; work out a date such as \"Friday\" or \"next Tuesday\" from today's date. \"\" when the reply gives no date for that item. A date the reply gives for several items holds for each of them.",
		"- Write no person or date the reply does not give.",
		"",
		"Return only JSON matching the provided schema.",
	}, "\n")
	var user strings.Builder
	user.WriteString("Today, when the organizer replied, is " + r.Today.Format("Monday 2006-01-02") + " in the office's time zone, " + r.Today.Location().String() + "; read every date in it.\n")
	user.WriteString("The organizer is " + r.Organizer + ".\n")
	user.WriteString("\nThe items the ask listed:\n")
	for _, it := range r.Items {
		user.WriteString(strconv.Itoa(it.Number) + ". " + it.Text)
		if it.Owner != "" {
			user.WriteString(" (promised by " + it.Owner + ", outside Theorem)")
		}
		user.WriteString("\n")
	}
	if len(r.Selected) > 0 {
		user.WriteString("\nThe options the organizer selected: " + strings.Join(r.Selected, "; ") + "\n")
	}
	user.WriteString("\nThe organizer's reply:\n")
	user.WriteString(r.Text)
	return []llm.Message{{Role: "system", Content: system}, {Role: "user", Content: user.String()}}
}

// organizerReplySchema is the schema an organizer's reply is read in.
// Strict structured output takes it (jsonschema.Strict).
func organizerReplySchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"assignments": map[string]any{
				"type":        "array",
				"description": "One for each listed item the reply gives a person for.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"number": map[string]any{"type": "integer", "description": "The item's number in the ask."},
						"person": map[string]any{"type": "string", "description": "Who takes it, as the reply names them; the organizer's name for me or I."},
						"due":    map[string]any{"type": "string", "description": "The date the reply gives for it, YYYY-MM-DD; empty when it gives none."},
					},
					"required":             []string{"due", "number", "person"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"assignments"},
		"additionalProperties": false,
	}
}
