package phone

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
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

// WithIdempotencyKey makes every write under ctx but a delete carry key, so a
// write sent again after a lost answer is made once.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

// Dispatch authenticates the phone with a personal token. Writes that
// require a session actor name the phone session in the request body.
type Dispatch struct {
	base   string
	token  string
	client *http.Client
	// Assignee is whose Inbox is read: "me" for the token's person.
	Assignee string
	// UserAgent is the program's name in Dispatch's request log.
	UserAgent string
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
	// More is what the answer holds beyond Code and Message, as JSON, cut to
	// 1500 characters: a refusal can say what to do next, such as the issues a
	// new one would repeat.
	More string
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
	// The path goes right behind the server's own address, so one that begins
	// with a name could send the token to another host.
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%w: %s %s: the path does not begin with /", errNotSent, method, route)
	}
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
	if d.UserAgent != "" {
		req.Header.Set("User-Agent", d.UserAgent)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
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

// maxMessage is the most of a refusal's message that an error tells.
const maxMessage = 300

// answerError reads a refusal's code and message, as Dispatch and GitHub
// shape them ({"code","error"}, {"error":{"code","message"}}, {"message"}),
// and what else it holds.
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
			e.Message = cmp.Or(e.Message, text)
		case json.Unmarshal(flat.Error, &nested) == nil:
			e.Code, e.Message = cmp.Or(e.Code, nested.Code), cmp.Or(e.Message, nested.Message)
		}
	}
	e.More = cut(beyond(data, e.Message), 1500)
	if len(e.Message) > maxMessage {
		e.Message = e.Message[:maxMessage]
	}
	return e
}

// beyond is the refusal data without its code, the members that hold message
// again, and those that Dispatch gives every refusal as a problem document;
// empty where no member is left. A message too long for an error stays in it.
func beyond(data []byte, message string) string {
	var members map[string]json.RawMessage
	if json.Unmarshal(data, &members) != nil {
		return string(bytes.TrimSpace(data))
	}
	repeated := []string{"code"}
	if members["detail"] != nil {
		repeated = append(repeated, "type", "title", "status")
	}
	if bytes.Equal(members["detail"], members["error"]) {
		repeated = append(repeated, "detail")
	}
	maps.DeleteFunc(members, func(name string, value json.RawMessage) bool {
		var text string
		return slices.Contains(repeated, name) ||
			len(message) <= maxMessage && json.Unmarshal(value, &text) == nil && text == message
	})
	if len(members) == 0 {
		return ""
	}
	rest, err := json.Marshal(members)
	if err != nil {
		return string(data)
	}
	return string(rest)
}

// reader reads Dispatch's pages for route, its errors naming route alone.
func (d *Dispatch) reader(route string) func(context.Context, string, any) error {
	return func(ctx context.Context, path string, into any) error {
		return d.call(ctx, http.MethodGet, route, path, nil, into)
	}
}

// Inbox reads the open asks that wait on the assignee and whose turn is a
// person's (waiting_on human), each with its thread: those of the most urgent
// issues first, and of one urgency the latest active first.
func (d *Dispatch) Inbox(ctx context.Context) ([]Ask, error) {
	type ranked struct {
		Ask
		// Priority is the issue's own, else that of the nearest issue above it.
		Priority *int `json:"resolved_priority"`
	}
	type entry struct {
		Kind string  `json:"kind"`
		Ask  *ranked `json:"ask"`
	}
	path := "/api/v2/me/inbox?type=question&type=decision&type=approval&waiting_on=" + url.QueryEscape(d.Assignee)
	entries, err := dispatch.ReadList(ctx, path, func(e *entry) string {
		if e.Ask == nil {
			return ""
		}
		return e.Ask.ID
	}, d.reader("inbox"))
	if err != nil {
		return nil, err
	}
	var asks []*ranked
	for _, e := range entries {
		if e.Kind != "ask" {
			continue
		}
		if e.Ask == nil {
			return nil, errors.New("GET inbox: an entry holds no ask")
		}
		if err := e.Ask.whole(); err != nil {
			return nil, fmt.Errorf("GET inbox: %w", err)
		}
		if e.Ask.WaitingOn == "" {
			return nil, errors.New("GET inbox: an ask does not say whose turn it is")
		}
		if e.Ask.WaitingOn == "human" {
			asks = append(asks, e.Ask)
		}
	}
	// Dispatch gives the latest active first, and a stable sort keeps that.
	slices.SortStableFunc(asks, func(a, b *ranked) int {
		switch {
		case a.Priority != nil && b.Priority != nil:
			return cmp.Compare(*a.Priority, *b.Priority)
		case a.Priority != nil:
			return -1
		case b.Priority != nil:
			return 1
		}
		return 0
	})
	out := make([]Ask, 0, len(asks))
	for _, a := range asks {
		out = append(out, a.Ask)
	}
	return out, nil
}

// whole reports the member without which an ask would be read as one that
// nobody replied to.
func (a *Ask) whole() error {
	if a.ID == "" {
		return errors.New("the answer holds no ask")
	}
	if a.Thread == nil || a.Thread.Replies == nil {
		return errors.New("the answer holds no thread")
	}
	return nil
}

// ReadAsk reads one ask with its thread.
func (d *Dispatch) ReadAsk(ctx context.Context, id string) (Ask, error) {
	if !safeID(id) {
		return Ask{}, errors.New("an ask id is letters, digits and dashes")
	}
	var a Ask
	if err := d.call(ctx, http.MethodGet, "ask", "/api/v2/asks/"+id+"?include=thread", nil, &a); err != nil {
		return Ask{}, err
	}
	if err := a.whole(); err != nil {
		return Ask{}, fmt.Errorf("GET ask: %w", err)
	}
	return a, nil
}

// commentHead is who wrote a comment, and the issue that it is on.
type commentHead struct {
	ID       string `json:"id"`
	IssueKey string `json:"issue_key"`
	Author   Author `json:"author"`
}

func (d *Dispatch) commentHead(ctx context.Context, id string) (commentHead, error) {
	if !safeID(id) {
		return commentHead{}, errors.New("a comment id is letters, digits and dashes")
	}
	var head commentHead
	if err := d.call(ctx, http.MethodGet, "comment_head", "/api/v2/comments/"+id, nil, &head); err != nil {
		return commentHead{}, err
	}
	if head.ID == "" || head.Author.Kind == "" || head.Author.ID == "" {
		return commentHead{}, errors.New("GET comment: the answer has no comment or author")
	}
	return head, nil
}

// VersionText reads one version of a document as markdown.
func (d *Dispatch) VersionText(ctx context.Context, artifactID string, version int) (string, error) {
	if !safeID(artifactID) || version <= 0 {
		return "", errors.New("a document id and a version are required")
	}
	var v struct {
		Markdown *string `json:"markdown"`
	}
	if err := d.call(ctx, http.MethodGet, "artifact_version", "/api/v2/artifacts/"+artifactID+"/versions/"+strconv.Itoa(version), nil, &v); err != nil {
		return "", err
	}
	if v.Markdown == nil {
		return "", errors.New("GET artifact_version: the answer holds no text")
	}
	return *v.Markdown, nil
}

// errNotSent marks a write's error as one from before any request went out.
var errNotSent = errors.New("not sent")

// errNoReceipt marks an answer to a write that does not show the write
// made: Dispatch may or may not have made it.
var errNoReceipt = errors.New("the answer does not show the write made")

// Act is a decision of Sami's on an ask: an answer to a question, a decline,
// or the verdict on an approval.
type Act struct {
	Ask string `json:"ask"`
	// Outcome is answered, declined, approved or changes_requested.
	Outcome string `json:"outcome"`
	// Selected, labels of options, and Text are an answer's.
	Selected []string `json:"selected,omitempty"`
	Text     string   `json:"text,omitempty"`
	// Reason is the words of every other act.
	Reason string `json:"reason,omitempty"`
	// Artifacts are all the documents of an approval, each at the version
	// read. An act that replaces another names none: Dispatch takes those of
	// the act replaced.
	Artifacts []ActDocument `json:"artifacts,omitempty"`
	// ExpectedEditedAt is the ask's edited_at when it was read to Sami, null
	// for one never edited. Dispatch refuses the act if the ask changed since.
	ExpectedEditedAt *string `json:"expected_edited_at"`
	// Replaces is the id of Sami's act that this one corrects.
	Replaces string `json:"replaces,omitempty"`
}

// ActDocument is a document at the version that an act decides on.
type ActDocument struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

// actRoute is the name of Decide's calls in an HTTPError.
const actRoute = "answer"

// Decide records act. Its receipt must name the ask and the outcome, with the
// labels of an answer and, when it gives them, the words sent; any other
// answer is errNoReceipt.
func (d *Dispatch) Decide(ctx context.Context, act *Act) error {
	if !safeID(act.Ask) {
		return fmt.Errorf("%w: an ask id is letters, digits and dashes", errNotSent)
	}
	var got struct {
		Ask      string   `json:"ask_id"`
		Outcome  string   `json:"outcome"`
		Selected []string `json:"selected"`
		Text     *string  `json:"text"`
	}
	if err := d.call(ctx, http.MethodPost, actRoute, "/api/v2/answers", act, &got); err != nil {
		return err
	}
	slices.Sort(got.Selected)
	want := slices.Sorted(slices.Values(act.Selected))
	switch {
	case got.Ask != act.Ask:
		return fmt.Errorf("%w: it names ask %q", errNoReceipt, got.Ask)
	case got.Outcome != act.Outcome:
		return fmt.Errorf("%w: the ask is %q, not %s", errNoReceipt, got.Outcome, act.Outcome)
	case act.Outcome == "answered" && !slices.Equal(got.Selected, want):
		return fmt.Errorf("%w: it holds the choice %q, not %q", errNoReceipt, got.Selected, want)
	case got.Text != nil && *got.Text != act.Text+act.Reason:
		return fmt.Errorf("%w: it holds other text than was sent", errNoReceipt)
	}
	return nil
}

// standingAct is the id of the act that the answer of ask askID rests on. The
// ask itself does not name it.
func (d *Dispatch) standingAct(ctx context.Context, askID string) (string, error) {
	var got struct {
		Items []struct {
			ID  string `json:"id"`
			Ask struct {
				Current bool `json:"current"`
			} `json:"ask"`
		} `json:"items"`
	}
	if err := d.call(ctx, http.MethodGet, "answers", "/api/v2/answers?ask="+url.QueryEscape(askID), nil, &got); err != nil {
		return "", err
	}
	for _, act := range got.Items {
		if act.Ask.Current && act.ID != "" {
			return act.ID, nil
		}
	}
	return "", errors.New("GET answers: no answer of the ask stands")
}

const phoneSessionID = "ghost-wispr-phone"

// phoneActor is the member of a JSON body that names the phone session, for
// the model to put in a body of its own.
const phoneActor = `"actor":{"kind":"session","id":"` + phoneSessionID + `"}`

func voiceActor(signature string) map[string]any {
	return map[string]any{
		"kind":   "session",
		"id":     phoneSessionID,
		"origin": map[string]string{"session_title": signature},
	}
}

// Comment writes on an issue as the phone session and returns the comment
// ID. It can write under an ask or reply to a comment: Dispatch takes one place
// alone, so the issue of those is the caller's to check. A receipt that
// includes a body must match the text sent.
func (d *Dispatch) Comment(ctx context.Context, key, body, askID, replyTo, signature, replySession string) (string, error) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if !issueKey(key) {
		return "", fmt.Errorf("%w: an issue key is a project key, a dash and a number", errNotSent)
	}
	in := map[string]any{"body": body, "actor": voiceActor(signature)}
	switch {
	case askID != "":
		in["ask"] = askID
	case replyTo != "":
		in["reply_to"] = replyTo
		if replySession != "" {
			in["mentions"] = []map[string]string{{"target": "session:" + replySession}}
			in["delivery"] = "steer"
		}
	default:
		in["issue"] = key
	}
	var answer struct {
		ID   string `json:"id"`
		Body string `json:"body"`
	}
	if err := d.call(ctx, http.MethodPost, "comment", "/api/v2/comments", in, &answer); err != nil {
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

// CreateIssue files an issue as the phone session and returns its key.
func (d *Dispatch) CreateIssue(ctx context.Context, n *dispatch.NewIssue, signature string) (string, error) {
	in := map[string]any{
		"project": strings.ToUpper(strings.TrimSpace(n.Project)),
		"title":   n.Title,
		"spec":    n.Body,
		"actor":   voiceActor(signature),
	}
	if n.Parent != "" {
		in["parent"] = strings.ToUpper(strings.TrimSpace(n.Parent))
	}
	var answer struct {
		Key string `json:"key"`
	}
	if err := d.call(ctx, http.MethodPost, "issue", "/api/v2/issues", in, &answer); err != nil {
		return "", err
	}
	if answer.Key == "" {
		return "", fmt.Errorf("%w: POST issue: the answer has no key", errNoReceipt)
	}
	return answer.Key, nil
}

// People lists the people in Dispatch.
func (d *Dispatch) People(ctx context.Context) ([]dispatch.Person, error) {
	return dispatch.ReadPeople(ctx, d.reader("people"))
}

// Agent is an agent session Dispatch lists.
type Agent struct {
	SessionID    string `json:"session_id"`
	Title        string `json:"title"`
	State        string `json:"state"` // live or unresponsive
	LastActivity string `json:"last_activity"`
	LastSeen     int64  `json:"last_seen"` // Unix milliseconds
}

// Agents are the agent sessions that run now, the last seen first. Sessions
// leave at any time, so they are read by their ids and not by offset.
func (d *Dispatch) Agents(ctx context.Context) ([]Agent, error) {
	agents, err := dispatch.ReadListByKey(ctx, "/api/v2/agents", func(a *Agent) string { return a.SessionID }, d.reader("agents"))
	slices.SortFunc(agents, func(a, b Agent) int {
		return cmp.Or(cmp.Compare(b.LastSeen, a.LastSeen), cmp.Compare(a.SessionID, b.SessionID))
	})
	return agents, err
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

// DeleteComment deletes a comment the phone session wrote.
func (d *Dispatch) DeleteComment(ctx context.Context, id, signature string) error {
	if !safeID(id) {
		return fmt.Errorf("%w: a comment id is letters, digits and dashes", errNotSent)
	}
	return d.call(ctx, http.MethodDelete, "delete_comment", "/api/v2/comments/"+id, map[string]any{"actor": voiceActor(signature)}, nil)
}

const (
	// Dispatch answers a text to an agent before it has tried to deliver it. Most
	// tries end within a second, and the voice waits no longer.
	settleWithin = time.Second
	settleEvery  = 200 * time.Millisecond
)

// SendToAgent sends a session a message as the token's person, with the
// delivery mode btw (a side question), aside or steer, and returns the
// message's id and what became of its delivery within a second. An answer that
// gives the message's body must give the body sent; any other is
// errNoReceipt.
func (d *Dispatch) SendToAgent(ctx context.Context, session, body, delivery, inReplyTo string) (MessageSent, error) {
	if !safeID(session) {
		return MessageSent{}, fmt.Errorf("%w: a session id is letters, digits and dashes", errNotSent)
	}
	in := map[string]string{"body": body, "delivery": delivery}
	if inReplyTo != "" {
		in["reply_to"] = inReplyTo
	} else {
		in["agent"] = session
	}
	var answer struct {
		ID         string     `json:"id"`
		Body       string     `json:"body"`
		Deliveries deliveries `json:"deliveries"`
	}
	if err := d.call(ctx, http.MethodPost, "send_to_agent", "/api/v2/comments", in, &answer); err != nil {
		return MessageSent{}, err
	}
	switch {
	case answer.ID == "":
		return MessageSent{}, fmt.Errorf("%w: POST message: the answer has no id", errNoReceipt)
	case answer.Body != "" && answer.Body != body:
		return MessageSent{}, fmt.Errorf("%w: POST message: the answer holds another body than was sent", errNoReceipt)
	}
	out := MessageSent{ID: answer.ID}
	out.State, out.Error = answer.Deliveries.latest()
	settling, stop := context.WithTimeout(ctx, settleWithin)
	defer stop()
	for out.State == "pending" {
		select {
		case <-settling.Done():
			return out, nil
		case <-time.After(settleEvery):
		}
		var settled struct {
			Deliveries deliveries `json:"deliveries"`
		}
		if d.call(settling, http.MethodGet, "delivery", "/api/v2/comments/"+url.PathEscape(out.ID)+"?include=deliveries", nil, &settled) != nil {
			// Dispatch has the text, whatever became of this read.
			return out, nil
		}
		if state, problem := settled.Deliveries.latest(); state != "" {
			out.State, out.Error = state, problem
		}
	}
	return out, nil
}

// deliveries is what became of a text: an entry for each attempt, or one for
// each recipient with its attempts.
type deliveries []struct {
	attempt
	Attempts []attempt `json:"attempts"`
}

type attempt struct {
	Attempt int     `json:"attempt"`
	State   string  `json:"state"`
	Error   *string `json:"error"`
}

// latest is the state and the error of the last attempt, both empty where there
// is none.
func (d deliveries) latest() (state, problem string) {
	var last attempt
	for _, to := range d {
		if to.Attempts == nil {
			to.Attempts = []attempt{to.attempt}
		}
		for _, a := range to.Attempts {
			if a.Attempt >= last.Attempt {
				last = a
			}
		}
	}
	if last.Error != nil {
		problem = *last.Error
	}
	return last.State, problem
}

// MessageSent is a message Dispatch took: its id, and its latest delivery
// attempt's state ("sent", "queued" for a session not running now,
// "pending", "failed") and error.
type MessageSent struct {
	ID, State, Error string
}

// ConversationReply is a reply to a message.
type ConversationReply struct {
	ID        string  `json:"id"`
	Author    *Author `json:"author,omitempty"`
	Body      string  `json:"body"`
	CreatedAt string  `json:"created_at,omitempty"`
}

// Replies reads the replies in the thread of message id that a session wrote.
func (d *Dispatch) Replies(ctx context.Context, id string) ([]ConversationReply, error) {
	if !safeID(id) {
		return nil, errors.New("a message id is letters, digits and dashes")
	}
	var message struct {
		Replies []ConversationReply `json:"replies"`
	}
	if err := d.call(ctx, http.MethodGet, "message", "/api/v2/comments/"+id, nil, &message); err != nil {
		return nil, err
	}
	if message.Replies == nil {
		return nil, errors.New("GET message: the answer holds no replies")
	}
	var out []ConversationReply
	for _, r := range message.Replies {
		if r.Author == nil || r.Author.Kind != "session" || strings.TrimSpace(r.Body) == "" {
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

// logf is slog's Info with a format, for a nil Logf.
func logf(format string, args ...any) { slog.Info(fmt.Sprintf(format, args...)) }
