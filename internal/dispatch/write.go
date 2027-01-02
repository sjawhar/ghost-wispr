package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
)

// ErrNoActor means the Pi has no current Envoy session to attribute a write to.
var ErrNoActor = errors.New("dispatch: no current Envoy session")

// ErrParentRefused means Dispatch would not create the issue under its parent.
var ErrParentRefused = errors.New("dispatch: parent refused")

// ErrAssigned means Dispatch did not confirm the new issue is unassigned and unrouted.
var ErrAssigned = errors.New("dispatch_assigned")

// ErrRecipientUnconfirmed means Dispatch created the ask but did not confirm
// it waits on the person it was sent for.
var ErrRecipientUnconfirmed = errors.New("dispatch: ask created but its recipient was not confirmed")

func (r *Refusal) Error() string {
	return fmt.Sprintf("dispatch: refused %d %s", r.Status, r.Code)
}

// SetActorSource supplies the Pi's current Envoy session ID. Set it before
// sharing the client; the function is called for each write, not at setup.
func (c *Client) SetActorSource(source func() string) { c.actorSource = source }

type writeActor struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func (c *Client) writeActor() (writeActor, error) {
	if c.actorSource == nil {
		return writeActor{}, ErrNoActor
	}
	id := strings.TrimSpace(c.actorSource())
	if id == "" {
		return writeActor{}, ErrNoActor
	}
	return writeActor{Kind: "session", ID: id}, nil
}

// A party address in a comment can deliver to an agent. Use a delimiter
// longer than every existing backtick run so an existing span cannot close it.
var partyAddress = regexp.MustCompile("dispatch://(?:agent|role)/[^\\s\\p{Z}<>\"'`\\[\\]|]+")

func quotePartyAddresses(body string) string {
	locations := partyAddress.FindAllStringIndex(body, -1)
	if len(locations) == 0 {
		return body
	}
	maxRun, run := 0, 0
	for i := range len(body) {
		if body[i] == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	delimiter := strings.Repeat("`", maxRun+1)
	var out strings.Builder
	last := 0
	for _, location := range locations {
		out.WriteString(body[last:location[0]])
		if location[0] > 0 && (body[location[0]-1] == '\\' || body[location[0]-1] == '`') {
			out.WriteByte(' ')
		}
		// A long run can open a fence even after a list or quote marker.
		if len(delimiter) >= 3 {
			out.WriteString("&#8203;")
		}
		address := body[location[0]:location[1]]
		trimmed := strings.TrimRight(address, ".,;:!?)*_~")
		out.WriteString(delimiter)
		out.WriteString(trimmed)
		if strings.HasSuffix(trimmed, "\\") {
			out.WriteByte(' ')
		}
		out.WriteString(delimiter)
		if location[1] < len(body) && body[location[1]] == '`' {
			out.WriteByte(' ')
		}
		out.WriteString(address[len(trimmed):])
		last = location[1]
	}
	out.WriteString(body[last:])
	return out.String()
}

// CreateIssue creates an unrouted, unassigned issue.
//
//nolint:gocritic // Writer takes NewIssue by value.
func (c *Client) CreateIssue(ctx context.Context, n NewIssue) (Created, error) {
	actor, err := c.writeActor()
	if err != nil {
		return Created{}, err
	}
	body := struct {
		Project    string     `json:"project"`
		Title      string     `json:"title"`
		Spec       string     `json:"spec"`
		Parent     string     `json:"parent,omitempty"`
		Unassigned bool       `json:"unassigned"`
		Actor      writeActor `json:"actor"`
	}{n.Project, n.Title, quotePartyAddresses(n.Body), n.Parent, true, actor}
	var answer struct {
		ID       string          `json:"id"`
		Key      string          `json:"key"`
		Assignee json.RawMessage `json:"assignee"`
		Route    json.RawMessage `json:"route"`
	}
	err = c.write(ctx, http.MethodPost, "/api/v1/issues", body, &answer, n.Parent != "")
	if err != nil {
		return Created{}, err
	}
	if answer.Key == "" {
		return Created{}, errors.New("dispatch: issue answer has no key")
	}
	created := Created{ID: answer.ID, Key: answer.Key, Link: "dispatch://" + answer.Key}
	if !bytes.Equal(bytes.TrimSpace(answer.Assignee), []byte("null")) || !bytes.Equal(bytes.TrimSpace(answer.Route), []byte("null")) {
		return created, ErrAssigned
	}
	return created, nil
}

// Comment posts a comment without delivering any party address in its body.
func (c *Client) Comment(ctx context.Context, key, body string) (Created, error) {
	actor, err := c.writeActor()
	if err != nil {
		return Created{}, err
	}
	key, err = NormalizeIssueKey(key)
	if err != nil {
		return Created{}, err
	}
	var answer struct {
		ID string `json:"id"`
	}
	err = c.write(ctx, http.MethodPost, "/api/v1/issues/"+key+"/comments", struct {
		Body  string     `json:"body"`
		Actor writeActor `json:"actor"`
	}{quotePartyAddresses(body), actor}, &answer, false)
	if err != nil {
		return Created{}, err
	}
	if answer.ID == "" {
		return Created{}, errors.New("dispatch: comment answer has no id")
	}
	return Created{ID: answer.ID, Key: key, Link: "dispatch://" + key + "/comment/" + answer.ID}, nil
}

// Answer answers one attempt of Dispatch's to deliver comment id to the
// current session, for target, the mention or the route it was delivered for
// (session:<id> or role:<name>). Dispatch keeps the first answer to an attempt
// and posts no second, so a caller may send it again. A direct message is a
// comment with the same id, and Dispatch's replies route takes the target
// every time; an address stored before the target was kept names none, and
// was delivered to the current session.
//
// The address is built here, when the answer is sent, from what the caller
// stored: a held message is answered hours after its delivery. Where the
// comment's reply route has ended (410) or is gone (404 NO_ROUTE), the same
// answer goes once to the delivery's own reply route, which names the comment
// and the target in its id and takes no target in its body. Neither request
// carries an Idempotency-Key, so the second cannot reuse the first's.
//
// The words mention nobody: an address of an agent or a role in them is put
// in a code span (quotePartyAddresses), as Dispatch refuses a reply in a
// direct conversation that mentions somebody (400 MENTION_INPUT).
func (c *Client) Answer(ctx context.Context, id, target string, attempt int, body string) error {
	actor, err := c.writeActor()
	if err != nil {
		return err
	}
	if !validSlug(id) {
		return errors.New("dispatch: the delivery names no id this client may put in a path")
	}
	if target == "" {
		target = actor.Kind + ":" + actor.ID
	}
	if !validTarget(target) {
		return errors.New("dispatch: the delivery names no session or role this client may answer for")
	}
	body = quotePartyAddresses(body)
	err = c.write(ctx, http.MethodPost, "/api/v2/comments/"+id+"/replies", struct {
		Body    string     `json:"body"`
		Attempt int        `json:"attempt"`
		Target  string     `json:"target"`
		Actor   writeActor `json:"actor"`
	}{body, attempt, target, actor}, nil, false)
	var refused *Refusal
	if !errors.As(err, &refused) || !refused.RouteGone() {
		return err
	}
	return c.write(ctx, http.MethodPost, "/api/v2/deliveries/"+id+":"+target+"/replies", struct {
		Body    string     `json:"body"`
		Attempt int        `json:"attempt"`
		Actor   writeActor `json:"actor"`
	}{body, attempt, actor}, nil, false)
}

// validTarget reports whether target names a session or a role, as a
// delivery's target does, in a form that a path segment can hold.
func validTarget(target string) bool {
	kind, name, found := strings.Cut(target, ":")
	return found && (kind == "session" || kind == "role") && validSlug(name)
}

// OpenAsk opens a question on an issue.
func (c *Client) OpenAsk(ctx context.Context, key string, ask NewAsk) (Created, error) {
	actor, err := c.writeActor()
	if err != nil {
		return Created{}, err
	}
	key, err = NormalizeIssueKey(key)
	if err != nil {
		return Created{}, err
	}
	recipient := strings.TrimSpace(ask.AskedOf)
	address, err := mail.ParseAddress(recipient)
	if err != nil || address.Address != recipient || !strings.Contains(recipient, "@") {
		return Created{}, errors.New("dispatch: ask recipient must be an email address")
	}
	var answer struct {
		ID              string `json:"id"`
		WaitingOnPerson string `json:"waiting_on_person"`
	}
	err = c.write(ctx, http.MethodPost, "/api/v1/issues/"+key+"/asks", struct {
		Question string     `json:"question"`
		AskedOf  string     `json:"asked_of"`
		Actor    writeActor `json:"actor"`
	}{quotePartyAddresses(ask.Text), recipient, actor}, &answer, false)
	if err != nil {
		return Created{}, err
	}
	if answer.ID == "" {
		return Created{}, errors.New("dispatch: ask answer has no id")
	}
	created := Created{ID: answer.ID, Key: key, Link: "dispatch://" + key + "/ask/" + answer.ID}
	if !strings.EqualFold(answer.WaitingOnPerson, recipient) {
		return created, ErrRecipientUnconfirmed
	}
	return created, nil
}

// DeleteComment deletes a comment authored by the current session.
func (c *Client) DeleteComment(ctx context.Context, id string) error {
	actor, err := c.writeActor()
	if err != nil {
		return err
	}
	if !validSlug(id) {
		return errors.New("dispatch: invalid comment id")
	}
	return c.write(ctx, http.MethodDelete, "/api/v1/comments/"+id, struct {
		Actor writeActor `json:"actor"`
	}{actor}, nil, false)
}

// RetractAsk retracts an ask that was undone in the room.
func (c *Client) RetractAsk(ctx context.Context, id string) error {
	actor, err := c.writeActor()
	if err != nil {
		return err
	}
	if !validSlug(id) {
		return errors.New("dispatch: invalid ask id")
	}
	return c.write(ctx, http.MethodPost, "/api/v1/asks/"+id+"/resolve", struct {
		Kind   string     `json:"kind"`
		Reason string     `json:"reason"`
		Actor  writeActor `json:"actor"`
	}{"retracted", "undone in the room", actor}, nil, false)
}

// CloseIssue posts the reason, then closes the issue. A failed first write
// stops the second; a failure of the second can leave the reason posted.
func (c *Client) CloseIssue(ctx context.Context, key, reason string) error {
	actor, err := c.writeActor()
	if err != nil {
		return err
	}
	key, err = NormalizeIssueKey(key)
	if err != nil {
		return err
	}
	if err := c.write(ctx, http.MethodPost, "/api/v1/issues/"+key+"/messages", struct {
		Body  string     `json:"body"`
		Actor writeActor `json:"actor"`
	}{quotePartyAddresses(reason), actor}, nil, false); err != nil {
		return err
	}
	actor, err = c.writeActor()
	if err != nil {
		return err
	}
	return c.write(ctx, http.MethodPost, "/api/v1/issues/"+key+"/status-change", struct {
		Status string     `json:"status"`
		Actor  writeActor `json:"actor"`
	}{"done", actor}, nil, false)
}

func (c *Client) write(ctx context.Context, method, path string, body, into any, parent bool) error {
	data, err := json.Marshal(body)
	if err != nil {
		return errors.New("dispatch: cannot encode write")
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(path).String(), bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("dispatch: build write: %w", withoutURL(err))
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("%w: write: %w", ErrUnreachable, withoutURL(err))
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		refusal := &Refusal{Status: response.StatusCode}
		var payload struct {
			Code string `json:"code"`
		}
		if data, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes)); err == nil {
			_ = json.Unmarshal(data, &payload)
			refusal.Code = payload.Code
		}
		if parent && response.StatusCode == http.StatusForbidden && (refusal.Code == "DOCUMENT_WRITER_NOT_ARCHITECT" || (refusal.Code == "OAUTH_SCOPE_REQUIRED" && strings.Contains(response.Header.Get("WWW-Authenticate"), `scope="p0"`))) {
			return ErrParentRefused
		}
		return refusal
	}
	if into == nil {
		return nil
	}
	data, err = io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes))
	if err != nil {
		return fmt.Errorf("%w: read write answer: %w", ErrUnreachable, withoutURL(err))
	}
	if err := json.Unmarshal(data, into); err != nil {
		return errors.New("dispatch: decode write answer")
	}
	return nil
}
