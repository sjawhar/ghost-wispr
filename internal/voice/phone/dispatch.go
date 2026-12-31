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
// each at its own version). Dispatch's review route sets the verdict on all
// of them at once.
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

// Ask is an ask as the Inbox and the ask read give it.
type Ask struct {
	ID        string    `json:"id"`
	IssueKey  string    `json:"issue_key"`
	Kind      string    `json:"kind"`
	Question  string    `json:"question"`
	Options   []Option  `json:"options"`
	EditedAt  *string   `json:"edited_at"`
	WaitingOn string    `json:"waiting_on"`
	Urgency   string    `json:"urgency,omitempty"`
	State     string    `json:"state,omitempty"`
	CreatedAt string    `json:"created_at,omitempty"`
	Issue     *IssueRef `json:"issue,omitempty"`
	Author    *Author   `json:"author,omitempty"`
	Approval  *Approval `json:"approval,omitempty"`
	Thread    *Thread   `json:"thread,omitempty"`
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

// redact replaces each copy of token in data, so a service that echoes the
// credential in an answer or an error never passes it to the model, the
// page or the audit log.
func redact(data []byte, token string) []byte {
	if len(token) < minRedact || !bytes.Contains(data, []byte(token)) {
		return data
	}
	return bytes.ReplaceAll(data, []byte(token), []byte(redacted))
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
			return fmt.Errorf("%s %s: decode: %w", method, route, err)
		}
	}
	return nil
}

// answerError reads a refusal's code and message, as Dispatch and GitHub
// shape them ({"code","error"}, {"error":{"code","message"}}, {"message"}).
func answerError(method, route string, status int, data []byte) error {
	e := &HTTPError{Method: method, Route: route, Status: status}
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

// Answer answers a question ask with option labels and text. expectedEditedAt
// is the ask's edited_at when it was read, so an ask that changed since is
// refused.
func (d *Dispatch) Answer(ctx context.Context, askID string, selected []string, text string, expectedEditedAt *string) error {
	if !safeID(askID) {
		return errors.New("an ask id is letters, digits and dashes")
	}
	if selected == nil {
		selected = []string{}
	}
	body := map[string]any{"selected": selected, "expected_edited_at": expectedEditedAt}
	if text != "" {
		body["text"] = text
	} else {
		body["text"] = nil
	}
	return d.call(ctx, http.MethodPost, "answer", "/api/v1/asks/"+askID+"/answer", body, nil)
}

// Review approves (state "approved") or requests changes to (state
// "changes_requested") one version of a document: Dispatch answers the
// approval ask, and refuses a version that moved.
func (d *Dispatch) Review(ctx context.Context, artifactID string, version int, state, reason string) error {
	if !safeID(artifactID) || version <= 0 {
		return errors.New("a document id and a version are required")
	}
	body := map[string]any{"state": state}
	if reason != "" {
		body["reason"] = reason
	}
	return d.call(ctx, http.MethodPost, "review", "/api/v1/artifacts/"+artifactID+"/versions/"+strconv.Itoa(version)+"/reviews", body, nil)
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

// Comment comments on an issue as the token's person and returns the
// comment's id.
func (d *Dispatch) Comment(ctx context.Context, key, body string) (string, error) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if !issueKey(key) {
		return "", errors.New("an issue key is a project key, a dash and a number")
	}
	var answer struct {
		ID string `json:"id"`
	}
	if err := d.call(ctx, http.MethodPost, "comment", "/api/v1/issues/"+key+"/comments", map[string]string{"body": body}, &answer); err != nil {
		return "", err
	}
	if answer.ID == "" {
		return "", errors.New("POST comment: the answer has no id")
	}
	return answer.ID, nil
}

// DeleteComment deletes a comment the token's person wrote.
func (d *Dispatch) DeleteComment(ctx context.Context, id string) error {
	if !safeID(id) {
		return errors.New("a comment id is letters, digits and dashes")
	}
	return d.call(ctx, http.MethodDelete, "delete_comment", "/api/v1/comments/"+id, nil, nil)
}

// SendToAgent sends a session a message as the token's person, with the
// delivery mode btw (a side question), aside or steer, and returns the
// message's id and its delivery as the relay settled it.
func (d *Dispatch) SendToAgent(ctx context.Context, session, body, delivery, inReplyTo string) (MessageSent, error) {
	if !safeID(session) {
		return MessageSent{}, errors.New("a session id is letters, digits and dashes")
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
		Deliveries []deliveryOut `json:"deliveries"`
		Message    struct {
			ID         string        `json:"id"`
			Deliveries []deliveryOut `json:"deliveries"`
		} `json:"message"`
	}
	if err := d.call(ctx, http.MethodPost, "send_to_agent", "/api/v1/agents/"+session+"/messages", in, &answer); err != nil {
		return MessageSent{}, err
	}
	out := MessageSent{ID: answer.ID}
	deliveries := answer.Deliveries
	if out.ID == "" {
		out.ID, deliveries = answer.Message.ID, answer.Message.Deliveries
	}
	if out.ID == "" {
		return MessageSent{}, errors.New("POST message: the answer has no id")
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
		return errors.New("a message id is letters, digits and dashes")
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
