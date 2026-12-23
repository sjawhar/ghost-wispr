package dispatch

import (
	"context"
	"errors"
	"net/http"
	"time"
)

type idempotencyKeyContext struct{}

// WithIdempotencyKey has each write made under the returned context carry
// key as its Idempotency-Key: Dispatch answers a write sent again under the
// same key, after an answer that was lost, with the first write's answer
// and makes nothing twice.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyContext{}, key)
}

// IdempotencyKey is the key WithIdempotencyKey gave ctx, "" for none.
func IdempotencyKey(ctx context.Context) string {
	key, _ := ctx.Value(idempotencyKeyContext{}).(string)
	return key
}

// IssueUpdate is what UpdateIssue changes of an issue: its title and its
// due date (YYYY-MM-DD); an empty field stays as it is.
type IssueUpdate struct {
	Title   string
	DueDate string
}

// AskReply is an ask as its asker reads it back: its state (open, answered
// or resolved), the person it waits on, its answer once it has one, and the
// kind of resolution that closed it with no answer (declined, withdrawn,
// retracted).
type AskReply struct {
	State        string
	WaitingOn    string
	Answer       *AskAnswer
	ResolvedKind string
}

// AskAnswer is a person's answer to an ask: who answered, the labels of the
// options they selected, their text and when.
type AskAnswer struct {
	User     string
	Selected []string
	Text     string
	At       time.Time
}

// EditComment writes body over comment id, a comment the unit's session
// wrote: Dispatch keeps the body it replaces in the comment's history.
func (c *Client) EditComment(ctx context.Context, id, body string) error {
	actor, err := c.writeActor()
	if err != nil {
		return err
	}
	if !validSlug(id) {
		return errors.New("dispatch: invalid comment id")
	}
	return c.write(ctx, http.MethodPatch, "/api/v1/comments/"+id, struct {
		Body  string     `json:"body"`
		Actor writeActor `json:"actor"`
	}{quotePartyAddresses(body), actor}, nil, false)
}

// UpdateIssue changes issue key's title or due date. Dispatch refuses a due
// date on a closed issue (409 ISSUE_CLOSED).
func (c *Client) UpdateIssue(ctx context.Context, key string, u IssueUpdate) error {
	actor, err := c.writeActor()
	if err != nil {
		return err
	}
	key, err = NormalizeIssueKey(key)
	if err != nil {
		return err
	}
	if u.Title == "" && u.DueDate == "" {
		return errors.New("dispatch: an issue update changes nothing")
	}
	return c.write(ctx, http.MethodPatch, "/api/v1/issues/"+key, struct {
		Title   string     `json:"title,omitempty"`
		DueDate string     `json:"due_date,omitempty"`
		Actor   writeActor `json:"actor"`
	}{u.Title, u.DueDate, actor}, nil, false)
}

// Ask reads ask id back, with its answer or its resolution.
func (c *Client) Ask(ctx context.Context, id string) (AskReply, error) {
	if !validSlug(id) {
		return AskReply{}, errors.New("dispatch: invalid ask id")
	}
	var answer struct {
		Ask struct {
			State           string `json:"state"`
			WaitingOnPerson string `json:"waiting_on_person"`
			Answer          *struct {
				User     string     `json:"user"`
				Selected []string   `json:"selected"`
				Text     *string    `json:"text"`
				At       answerTime `json:"at"`
			} `json:"answer"`
			Resolution *struct {
				Kind string `json:"kind"`
			} `json:"resolution"`
		} `json:"ask"`
	}
	if err := c.get(ctx, "ask", "/api/v1/asks/"+id, nil, &answer); err != nil {
		return AskReply{}, err
	}
	reply := AskReply{State: answer.Ask.State, WaitingOn: answer.Ask.WaitingOnPerson}
	if a := answer.Ask.Answer; a != nil {
		reply.Answer = &AskAnswer{User: a.User, Selected: a.Selected, At: time.Time(a.At)}
		if a.Text != nil {
			reply.Answer.Text = *a.Text
		}
	}
	if r := answer.Ask.Resolution; r != nil {
		reply.ResolvedKind = r.Kind
	}
	return reply, nil
}

// answerTime is an answer's "at". time.Time's own decode error quotes the
// text it could not read, and a malformed "at" can hold the person's words.
type answerTime time.Time

func (t *answerTime) UnmarshalJSON(data []byte) error {
	var at time.Time
	if err := at.UnmarshalJSON(data); err != nil {
		return errors.New(`the answer's "at" is not a time`)
	}
	*t = answerTime(at)
	return nil
}
