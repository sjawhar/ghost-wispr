package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// maxAnswer bounds an answer the client reads from Dispatch or GitHub.
const maxAnswer = 8 << 20

// Option is one choice of a question ask.
type Option struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// IssueRef is the issue an ask is on.
type IssueRef struct {
	Key   string `json:"key"`
	Title string `json:"title"`
}

// Origin is where a session runs; its title says what it works on.
type Origin struct {
	SessionTitle string `json:"session_title"`
}

// Author is who wrote an ask or a reply: a session (ID its session id) or a
// person (ID their email).
type Author struct {
	Kind   string  `json:"kind"`
	ID     string  `json:"id"`
	Origin *Origin `json:"origin,omitempty"`
}

// ApprovedVersion is the version of a document a person approved last.
type ApprovedVersion struct {
	Version int `json:"version"`
}

// Approval is what an approval ask asks to approve: its primary document,
// and every document the ask holds (a spec and its verification document,
// each at its own version). An answer to the approval ask sets the verdict
// on all of them at once.
type Approval struct {
	ArtifactID       string           `json:"artifact_id"`
	Name             string           `json:"name"`
	Version          int              `json:"version"`
	RequestedVersion int              `json:"requested_version"`
	Approved         *ApprovedVersion `json:"approved,omitempty"`
	Documents        []ApprovalDoc    `json:"documents,omitempty"`
}

// ApprovalDoc is one document an approval ask asks to approve.
type ApprovalDoc struct {
	ArtifactID       string `json:"artifact_id"`
	Name             string `json:"name"`
	Version          int    `json:"version"`
	RequestedVersion int    `json:"requested_version"`
}

// Docs is every document the approval asks to approve: Documents, or the
// primary document alone when Dispatch lists none.
func (a *Approval) Docs() []ApprovalDoc {
	if len(a.Documents) > 0 {
		return a.Documents
	}
	return []ApprovalDoc{{ArtifactID: a.ArtifactID, Name: a.Name, Version: a.Version, RequestedVersion: a.RequestedVersion}}
}

// Reply is one reply in an ask's thread.
type Reply struct {
	Author    *Author `json:"author,omitempty"`
	Body      string  `json:"body"`
	CreatedAt string  `json:"created_at,omitempty"`
}

// Thread is an ask's thread as the Inbox gives it.
type Thread struct {
	Replies []Reply `json:"replies"`
}

// AskAnswer is the answer an ask holds.
type AskAnswer struct {
	Selected []string `json:"selected"`
	Text     *string  `json:"text"`
	At       *string  `json:"at"`
}

// Ask is an ask as the Inbox and the ask read give it.
type Ask struct {
	ID        string     `json:"id"`
	IssueKey  string     `json:"issue_key"`
	Kind      string     `json:"kind"`
	Question  string     `json:"question"`
	Options   []Option   `json:"options"`
	EditedAt  *string    `json:"edited_at"`
	WaitingOn string     `json:"waiting_on"`
	Urgency   string     `json:"urgency,omitempty"`
	State     string     `json:"state,omitempty"`
	CreatedAt string     `json:"created_at,omitempty"`
	Issue     *IssueRef  `json:"issue,omitempty"`
	Author    *Author    `json:"author,omitempty"`
	Approval  *Approval  `json:"approval,omitempty"`
	Thread    *Thread    `json:"thread,omitempty"`
	Answer    *AskAnswer `json:"answer,omitempty"`
}

// Title is the title of the ask's issue, else its key.
func (a *Ask) Title() string {
	if a.Issue != nil && a.Issue.Title != "" {
		return a.Issue.Title
	}
	return a.IssueKey
}

// AuthorSession is the id of the session that wrote the ask, or "".
func (a *Ask) AuthorSession() string {
	if a.Author != nil && a.Author.Kind == "session" {
		return a.Author.ID
	}
	return ""
}

// idempotencyKey is the context key of a write's Idempotency-Key.
type idempotencyKey struct{}

// WithIdempotencyKey makes every POST under ctx carry key, so a write sent
// again after a lost answer is made once.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

// Dispatch is the phone voice's Dispatch client. It acts with Sami's own
// token, which holds the person and approve scopes: a person's credential
// names no actor (routes.json: "a personal token holding the person scope -
// is that person and names nothing").
type Dispatch struct {
	base   string
	token  string
	client *http.Client
	// Assignee is the Inbox read's ?assignee=: "me" for the token's person.
	Assignee string
}

// NewDispatch returns a client for the server at base with token. A nil
// client sends through http.ProxyFromEnvironment with a 20 s timeout, so a
// broker's airlock proxy (HTTPS_PROXY) can put the real token on. The
// client follows no redirect: a proxy's redirect to a sign-in page would
// turn a write into a read that succeeds, and a write is never made on a
// redirect's word.
func NewDispatch(base, token string, client *http.Client) *Dispatch {
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	}
	own := *client
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Dispatch{base: strings.TrimRight(base, "/"), token: strings.TrimSpace(token), client: &own, Assignee: "me"}
}

// redacted is what stands for a token an answer echoes.
const redacted = "[redacted]"

// minRedact is the shortest token redact looks for: no credential is
// shorter, and a short word would be cut from ordinary text.
const minRedact = 8

// redact replaces each copy of token in data: its bytes as they stand, and
// in a JSON answer each string that holds it once decoded (an escape such
// as \u0074 spells the token in other bytes), so a service that echoes the
// credential never passes it to the model, the page or the audit log.
func redact(data []byte, token string) []byte {
	if len(token) < minRedact {
		return data
	}
	data = bytes.ReplaceAll(data, []byte(token), []byte(redacted))
	if !bytes.Contains(data, []byte(`\`)) {
		return data // no escape: what decodes is what stands
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return data
	}
	v, changed := redactValue(v, token)
	if !changed {
		return data
	}
	out, err := json.Marshal(v)
	if err != nil {
		return []byte(strconv.Quote(redacted))
	}
	return out
}

// redactValue replaces token in each string of a decoded JSON value, keys
// too, and reports whether it replaced any.
func redactValue(v any, token string) (any, bool) {
	switch x := v.(type) {
	case string:
		if strings.Contains(x, token) {
			return strings.ReplaceAll(x, token, redacted), true
		}
	case []any:
		changed := false
		for i := range x {
			var c bool
			x[i], c = redactValue(x[i], token)
			changed = changed || c
		}
		return x, changed
	case map[string]any:
		out := make(map[string]any, len(x))
		changed := false
		for k, e := range x {
			e, c := redactValue(e, token)
			if strings.Contains(k, token) {
				k, c = strings.ReplaceAll(k, token, redacted), true
			}
			out[k] = e
			changed = changed || c
		}
		return out, changed
	}
	return v, false
}

// redactErr is err with each copy of token replaced.
func redactErr(err error, token string) error {
	if err == nil || len(token) < minRedact || !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, redacted))
}

// HTTPError is an answer from Dispatch or GitHub that is no success. Code is
// the service's error code when it gave one.
type HTTPError struct {
	Method, Route string
	Status        int
	Code          string
	Message       string
	// Body is the answer, cut to 1500 characters: a refusal can say what to
	// do next, such as the issues a new one would repeat.
	Body string
}

func (e *HTTPError) Error() string {
	s := fmt.Sprintf("%s %s answered %d", e.Method, e.Route, e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// StatusOf is err's HTTP status, or 0.
func StatusOf(err error) int {
	var h *HTTPError
	if errors.As(err, &h) {
		return h.Status
	}
	return 0
}

func (d *Dispatch) call(ctx context.Context, method, route, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode %s: %w", route, err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.base+path, body)
	if err != nil {
		return err
	}
	if d.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPost {
		key, _ := ctx.Value(idempotencyKey{}).(string)
		if key == "" {
			key = uuid.NewString()
		}
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return redactErr(fmt.Errorf("%s %s: %w", method, route, err), d.token)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return redactErr(fmt.Errorf("%s %s: read: %w", method, route, err), d.token)
	}
	data = redact(data, d.token)
	if resp.StatusCode >= 300 {
		// A redirect is refused too: what it points at was not written.
		return answerError(method, route, resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return redactErr(fmt.Errorf("%s %s: decode: %w", method, route, err), d.token)
		}
	}
	return nil
}

// answerError reads a refusal's code and message, as Dispatch and GitHub
// shape them ({"code","error"}, {"error":{"code","message"}}, {"message"}).
func answerError(method, route string, status int, data []byte) error {
	e := &HTTPError{Method: method, Route: route, Status: status, Body: cut(string(data), 1500)}
	var flat struct {
		Code    string          `json:"code"`
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(data, &flat) == nil {
		e.Code, e.Message = flat.Code, flat.Message
		var text string
		var nested struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		switch {
		case json.Unmarshal(flat.Error, &text) == nil:
			if e.Message == "" {
				e.Message = text
			}
		case json.Unmarshal(flat.Error, &nested) == nil:
			if e.Code == "" {
				e.Code = nested.Code
			}
			if e.Message == "" {
				e.Message = nested.Message
			}
		}
	}
	if len(e.Message) > 300 {
		e.Message = e.Message[:300]
	}
	return e
}

// Inbox reads the open asks that wait on the assignee, in Dispatch's Inbox
// order: an ask whose turn is a person's (waiting_on human).
func (d *Dispatch) Inbox(ctx context.Context) ([]Ask, error) {
	var rows []Ask
	if err := d.call(ctx, http.MethodGet, "inbox", "/api/v1/inbox?assignee="+url.QueryEscape(d.Assignee), nil, &rows); err != nil {
		return nil, err
	}
	out := rows[:0]
	for i := range rows {
		if rows[i].WaitingOn == "human" {
			out = append(out, rows[i])
		}
	}
	return out, nil
}

// ReadAsk reads one ask with its thread. Dispatch answers {ask, replies, …};
// an answer that is the ask itself is read too.
func (d *Dispatch) ReadAsk(ctx context.Context, id string) (Ask, error) {
	if !safeID(id) {
		return Ask{}, errors.New("an ask id is letters, digits and dashes")
	}
	var raw json.RawMessage
	if err := d.call(ctx, http.MethodGet, "ask", "/api/v1/asks/"+id, nil, &raw); err != nil {
		return Ask{}, err
	}
	var envelope struct {
		Ask     *Ask    `json:"ask"`
		Replies []Reply `json:"replies"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Ask{}, fmt.Errorf("GET ask: decode: %w", err)
	}
	if envelope.Ask != nil && envelope.Ask.ID != "" {
		a := *envelope.Ask
		if len(envelope.Replies) > 0 {
			a.Thread = &Thread{Replies: envelope.Replies}
		}
		return a, nil
	}
	var a Ask
	if err := json.Unmarshal(raw, &a); err != nil {
		return Ask{}, fmt.Errorf("GET ask: decode: %w", err)
	}
	if a.ID == "" {
		return Ask{}, errors.New("GET ask: the answer holds no ask")
	}
	return a, nil
}

// VersionText reads one version of a document as markdown.
func (d *Dispatch) VersionText(ctx context.Context, artifactID string, version int) (string, error) {
	if !safeID(artifactID) || version <= 0 {
		return "", errors.New("a document id and a version are required")
	}
	var v struct {
		Markdown string `json:"markdown"`
		Content  string `json:"content"`
	}
	if err := d.call(ctx, http.MethodGet, "artifact_version", "/api/v1/artifacts/"+artifactID+"/versions/"+strconv.Itoa(version), nil, &v); err != nil {
		return "", err
	}
	if v.Markdown != "" {
		return v.Markdown, nil
	}
	return v.Content, nil
}

// errNotSent marks a write's error as one from before any request went out.
var errNotSent = errors.New("not sent")

// errNoReceipt marks an answer to a write that does not show the write
// made: Dispatch may or may not have made it.
var errNoReceipt = errors.New("the answer does not show the write made")

// Answer answers an ask with option labels and text: a question's choice,
// or an approval's verdict ("Approve", or "Request changes" with the reason
// as text). expectedEditedAt is the ask's edited_at when it was read to
// Sami: Dispatch refuses the answer at once if the ask changed since (409
// ASK_EDITED; a new version of any document an approval holds moves it) or
// closed (409 ASK_CLOSED). replaces is the time of the answer this one
// replaces, nil for the first. The answer must come back as the ask,
// answered with the labels and the text sent; any other answer is
// errNoReceipt.
func (d *Dispatch) Answer(ctx context.Context, askID string, selected []string, text string, expectedEditedAt, replaces *string) error {
	if !safeID(askID) {
		return fmt.Errorf("%w: an ask id is letters, digits and dashes", errNotSent)
	}
	if selected == nil {
		selected = []string{}
	}
	body := map[string]any{"selected": selected, "expected_edited_at": expectedEditedAt}
	if replaces != nil {
		body["expected_answer_at"] = replaces
	}
	if text != "" {
		body["text"] = text
	} else {
		body["text"] = nil
	}
	var got Ask
	if err := d.call(ctx, http.MethodPost, "answer", "/api/v1/asks/"+askID+"/answer", body, &got); err != nil {
		return err
	}
	return answered(&got, askID, selected, text)
}

// answered checks the answer route's receipt: ask askID, answered, with
// the labels sent and, when it gives the answer's text, the text sent.
func answered(a *Ask, askID string, selected []string, text string) error {
	switch {
	case a.ID != askID:
		return fmt.Errorf("%w: it names ask %q", errNoReceipt, a.ID)
	case a.State != "answered":
		return fmt.Errorf("%w: the ask is %q, not answered", errNoReceipt, a.State)
	case a.Answer == nil:
		return fmt.Errorf("%w: it holds no answer", errNoReceipt)
	}
	got, want := slices.Clone(a.Answer.Selected), slices.Clone(selected)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("%w: it holds the choice %q, not %q", errNoReceipt, a.Answer.Selected, selected)
	}
	if a.Answer.Text != nil && *a.Answer.Text != text {
		return fmt.Errorf("%w: it holds other text than was sent", errNoReceipt)
	}
	return nil
}

// Decline closes an ask with no answer, with an optional note.
func (d *Dispatch) Decline(ctx context.Context, askID, note string) error {
	if !safeID(askID) {
		return errors.New("an ask id is letters, digits and dashes")
	}
	body := map[string]any{}
	if note != "" {
		body["note"] = note
	}
	return d.call(ctx, http.MethodPost, "decline", "/api/v1/asks/"+askID+"/decline", body, nil)
}

// Comment comments on issue key as the token's person, under ask askID or
// comment replyTo when one is given, and returns the comment's id. An answer
// that gives the comment's body must give the body sent; any other is
// errNoReceipt.
func (d *Dispatch) Comment(ctx context.Context, key, body, askID, replyTo string) (string, error) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if !issueKey(key) {
		return "", fmt.Errorf("%w: an issue key is a project key, a dash and a number", errNotSent)
	}
	in := map[string]string{"body": body}
	if askID != "" {
		in["ask_id"] = askID
	} else if replyTo != "" {
		in["reply_to"] = replyTo
	}
	var answer struct {
		ID   string `json:"id"`
		Body string `json:"body"`
	}
	if err := d.call(ctx, http.MethodPost, "comment", "/api/v1/issues/"+key+"/comments", in, &answer); err != nil {
		return "", err
	}
	switch {
	case answer.ID == "":
		return "", fmt.Errorf("%w: POST comment: the answer has no id", errNoReceipt)
	case answer.Body != "" && answer.Body != body:
		return "", fmt.Errorf("%w: POST comment: the answer holds another body than was sent", errNoReceipt)
	}
	return answer.ID, nil
}

// NewIssue is an issue to create.
type NewIssue struct {
	Project string `json:"project"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Parent  string `json:"parent"`
}

// CreateIssue creates n as the token's person and returns its key.
func (d *Dispatch) CreateIssue(ctx context.Context, n *NewIssue) (string, error) {
	in := map[string]string{"project": strings.ToUpper(strings.TrimSpace(n.Project)), "title": n.Title, "spec": n.Body}
	if n.Parent != "" {
		in["parent"] = strings.ToUpper(strings.TrimSpace(n.Parent))
	}
	var answer struct {
		Key string `json:"key"`
	}
	if err := d.call(ctx, http.MethodPost, "issue", "/api/v1/issues", in, &answer); err != nil {
		return "", err
	}
	if answer.Key == "" {
		return "", fmt.Errorf("%w: POST issue: the answer has no key", errNoReceipt)
	}
	return answer.Key, nil
}

// Agent is an agent session Dispatch lists.
type Agent struct {
	SessionID    string `json:"session_id"`
	Title        string `json:"title"`
	State        string `json:"state"` // live or unresponsive
	LastActivity string `json:"last_activity"`
}

// Agents are the agent sessions that run now.
func (d *Dispatch) Agents(ctx context.Context) ([]Agent, error) {
	var out []Agent
	err := d.call(ctx, http.MethodGet, "agents", "/api/v1/agents", nil, &out)
	return out, err
}

// API calls any route of Dispatch's API, path with its query, with body, and
// returns its answer.
func (d *Dispatch) API(ctx context.Context, method, path string, body json.RawMessage) (json.RawMessage, error) {
	var in any
	if len(body) > 0 {
		in = body
	}
	route, _, _ := strings.Cut(path, "?")
	var out json.RawMessage
	err := d.call(ctx, method, route, path, in, &out)
	return out, err
}

// DeleteComment deletes a comment the token's person wrote.
func (d *Dispatch) DeleteComment(ctx context.Context, id string) error {
	if !safeID(id) {
		return fmt.Errorf("%w: a comment id is letters, digits and dashes", errNotSent)
	}
	return d.call(ctx, http.MethodDelete, "delete_comment", "/api/v1/comments/"+id, nil, nil)
}

// SendToAgent sends a session a message as the token's person, with the
// delivery mode btw (a side question), aside or steer, and returns the
// message's id and its delivery as the relay settled it. An answer that
// gives the message's body must give the body sent; any other is
// errNoReceipt.
func (d *Dispatch) SendToAgent(ctx context.Context, session, body, delivery, inReplyTo string) (MessageSent, error) {
	if !safeID(session) {
		return MessageSent{}, fmt.Errorf("%w: a session id is letters, digits and dashes", errNotSent)
	}
	in := map[string]string{"body": body, "delivery": delivery}
	if inReplyTo != "" {
		in["in_reply_to"] = inReplyTo
	}
	type deliveryOut struct {
		Attempt int     `json:"attempt"`
		State   string  `json:"state"`
		Error   *string `json:"error"`
	}
	var answer struct {
		ID         string        `json:"id"`
		Body       string        `json:"body"`
		Deliveries []deliveryOut `json:"deliveries"`
		Message    struct {
			ID         string        `json:"id"`
			Body       string        `json:"body"`
			Deliveries []deliveryOut `json:"deliveries"`
		} `json:"message"`
	}
	if err := d.call(ctx, http.MethodPost, "send_to_agent", "/api/v1/agents/"+session+"/messages", in, &answer); err != nil {
		return MessageSent{}, err
	}
	out := MessageSent{ID: answer.ID}
	deliveries, sent := answer.Deliveries, answer.Body
	if out.ID == "" {
		out.ID, deliveries, sent = answer.Message.ID, answer.Message.Deliveries, answer.Message.Body
	}
	switch {
	case out.ID == "":
		return MessageSent{}, fmt.Errorf("%w: POST message: the answer has no id", errNoReceipt)
	case sent != "" && sent != body:
		return MessageSent{}, fmt.Errorf("%w: POST message: the answer holds another body than was sent", errNoReceipt)
	}
	// The latest attempt is the one the relay settled now.
	latest := -1
	for i := range deliveries {
		if latest < 0 || deliveries[i].Attempt >= deliveries[latest].Attempt {
			latest = i
		}
	}
	if latest >= 0 {
		out.State = deliveries[latest].State
		if e := deliveries[latest].Error; e != nil {
			out.Error = *e
		}
	}
	return out, nil
}

// MessageSent is a message Dispatch took: its id, and its latest delivery
// attempt's state ("sent", "queued" for a session not running now,
// "pending", "failed") and error, as the relay settled it within a second.
type MessageSent struct {
	ID, State, Error string
}

// DeleteMessage deletes a message the token's person wrote.
func (d *Dispatch) DeleteMessage(ctx context.Context, id string) error {
	if !safeID(id) {
		return fmt.Errorf("%w: a message id is letters, digits and dashes", errNotSent)
	}
	return d.call(ctx, http.MethodDelete, "delete_message", "/api/v1/messages/"+id, nil, nil)
}

// ConversationReply is a reply in a message's conversation.
type ConversationReply struct {
	ID        string  `json:"id"`
	Author    *Author `json:"author,omitempty"`
	Body      string  `json:"body"`
	CreatedAt string  `json:"created_at,omitempty"`
}

// Replies reads the replies in the conversation of message id that a session
// wrote.
func (d *Dispatch) Replies(ctx context.Context, id string) ([]ConversationReply, error) {
	if !safeID(id) {
		return nil, errors.New("a message id is letters, digits and dashes")
	}
	var conversation struct {
		Replies  []ConversationReply `json:"replies"`
		Messages []ConversationReply `json:"messages"`
	}
	if err := d.call(ctx, http.MethodGet, "message", "/api/v1/messages/"+id, nil, &conversation); err != nil {
		return nil, err
	}
	all := slices.Concat(conversation.Replies, conversation.Messages)
	var out []ConversationReply
	for i := range all {
		r := all[i]
		if r.ID == id || r.Author == nil || r.Author.Kind != "session" || strings.TrimSpace(r.Body) == "" {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// safeID reports whether id may go into a path: letters, digits, dashes and
// underscores.
func safeID(id string) bool {
	if id == "" || len(id) > 100 {
		return false
	}
	for _, r := range id {
		allowed := r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !allowed {
			return false
		}
	}
	return true
}

// issueKey reports whether key is PROJECT-NUMBER.
func issueKey(key string) bool {
	project, number, ok := strings.Cut(key, "-")
	if !ok || project == "" || number == "" {
		return false
	}
	for _, r := range project {
		allowed := r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !allowed {
			return false
		}
	}
	_, err := strconv.Atoi(number)
	return err == nil
}

// FallbackTransport sends each request with Base. A read (GET) that Dispatch
// or a broker's proxy refuses with 401, 403 or 407 is read with CLI
// instead, and so is every read after it: a proxy that lets only the write
// routes through then still lets the voice read (the version 2 prototype's
// rule).
type FallbackTransport struct {
	Base http.RoundTripper
	// CLI reads a path and query, as `dispatch api --path` does; nil sends
	// every read with Base.
	CLI  func(ctx context.Context, pathAndQuery string) ([]byte, error)
	Logf func(format string, args ...any)
	cli  atomic.Bool
}

// RoundTrip implements http.RoundTripper.
func (t *FallbackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && t.CLI != nil && t.cli.Load() {
		return t.viaCLI(r)
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(r)
	if err != nil || r.Method != http.MethodGet || t.CLI == nil {
		return resp, err
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusProxyAuthRequired:
		_ = resp.Body.Close()
		if !t.cli.Swap(true) && t.Logf != nil {
			t.Logf("dispatch: the token's read was refused (HTTP %d); reading with the dispatch command from now on, writing with the token", resp.StatusCode)
		}
		return t.viaCLI(r)
	}
	return resp, nil
}

func (t *FallbackTransport) viaCLI(r *http.Request) (*http.Response, error) {
	out, err := t.CLI(r.Context(), r.URL.RequestURI())
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(out)),
		ContentLength: int64(len(out)), Request: r,
	}, nil
}

// DispatchCLI reads pathAndQuery with this machine's dispatch command and
// returns the JSON it printed.
func DispatchCLI(ctx context.Context, pathAndQuery string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "dispatch", "api", "--path", pathAndQuery)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("dispatch api: %w: %s", err, msg)
	}
	i := bytes.IndexAny(out, "[{")
	if i < 0 {
		return nil, errors.New("dispatch api: the answer holds no JSON")
	}
	return out[i:], nil
}

// logf is slog's Info with a format, for a nil Logf.
func logf(format string, args ...any) { slog.Info(fmt.Sprintf(format, args...)) }
