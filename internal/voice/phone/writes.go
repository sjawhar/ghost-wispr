package phone

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// writeWait bounds one write, its second try included.
const writeWait = 30 * time.Second

// undelivered is a message that Dispatch keeps and could not deliver.
type undelivered struct{ why string }

func (e *undelivered) Error() string {
	return "Dispatch keeps the message, but the agent did not get it: " + e.why
}

// unclear reports whether err leaves open that Dispatch made the write: no
// answer came, a server error, or an answer that does not show it.
func unclear(err error) bool {
	var u *undelivered
	if err == nil || errors.Is(err, errNotSent) || errors.As(err, &u) {
		return false
	}
	var h *HTTPError
	if errors.As(err, &h) && h.Code == "KEY_IN_FLIGHT" {
		return true
	}
	status := StatusOf(err)
	return status == 0 || status >= http.StatusInternalServerError
}

// gone reports whether err, a second delete's, says that the first one was
// made. Its code says so, not its status: an address that Dispatch does not
// serve answers 404 or 410 too, and a 409 can have another reason.
func gone(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && (h.Code == "POST_DELETED" || h.Status == http.StatusNotFound && strings.HasSuffix(h.Code, "NOT_FOUND"))
}

// movedOn are the refusals of an act whose words, documents or earlier answer
// changed after they were read.
var movedOn = []string{"ASK_EDITED", "ASK_ANSWER_CHANGED", "REVIEW_VERSION_MOVED", "APPROVAL_REQUEST_MOVED"}

type writeCallKey struct{}

// sendWrite repeats a write whose result is unclear under the same key.
func sendWrite[T any](ctx context.Context, f *Functions, key string, deletes bool, send func(context.Context) (T, error)) (T, error) {
	if key == "" {
		key = uuid.NewString()
	}
	ctx, cancel := context.WithTimeout(WithIdempotencyKey(ctx, key), writeWait)
	defer cancel()
	value, err := send(ctx)
	unknown := unclear(err)
	if unknown {
		if call, _ := ctx.Value(writeCallKey{}).(*tools.Call); call != nil {
			f.cfg.Audit.Write(call.ID, "send_again", map[string]any{"function": call.Name, "error": err.Error()})
		}
		select {
		case <-time.After(300 * time.Millisecond):
			value, err = send(ctx)
			if deletes && gone(err) {
				err = nil
			}
			unknown = unclear(err) || err != nil && deletes
		case <-ctx.Done():
		}
	}
	if err == nil {
		return value, nil
	}
	status, why := tools.StatusRefused, "Not done: "+err.Error()
	var h *HTTPError
	switch {
	case unknown:
		status = tools.StatusUnknown
		why = "Dispatch gave no clear answer, so it may or may not have been made: read it back to find out. " + err.Error()
	case errors.As(err, &h) && h.Route == actRoute && slices.Contains(movedOn, h.Code):
		why = "Not done: the ask changed since you read it. Call read_ask, tell the caller what it says now, and do what they say then."
	case h != nil && h.More != "":
		why += " The answer also holds: " + h.More
	}
	return value, &tools.WriteError{Status: status, Message: why}
}

func (f *Functions) write(ctx context.Context, call *tools.Call, title, text string, out map[string]any, deletes bool, send func(context.Context) error) tools.Result {
	act, err := f.set.DescribeWrite(call, title, text)
	if err != nil {
		return failed(err)
	}
	_, err = sendWrite(ctx, f, "", deletes, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, send(ctx)
	})
	if err != nil {
		var w *tools.WriteError
		if errors.As(err, &w) {
			return jsonOut(w.Status, map[string]any{"done": false, "error": w.Message})
		}
		return failed(err)
	}
	out["done"], out["act"] = true, act
	return jsonOut(tools.StatusOK, out)
}

// signed puts the configured attribution line under a person's words.
func (f *Functions) signed(text string) string {
	if f.cfg.Signature == "" {
		return text
	}
	return text + "\n\n" + f.cfg.Signature
}

// verdicts are the words that give an approval ask each of its answers.
var verdicts = map[string][]string{
	"Approve":         {"approve", "approved", "yes"},
	"Request changes": {"request changes", "changes requested", "changes", "reject", "rejected", "no"},
}

// outcomes are the outcomes of an approval, each by its option's label.
var outcomes = map[string]string{"approve": "approved", "request changes": "changes_requested"}

// verdict is the label of approval ask a's option that said names, as the
// ask lists it, else Dispatch's own.
func verdict(a *Ask, said string) (string, bool) {
	for label, words := range verdicts {
		if !slices.Contains(words, norm(said)) {
			continue
		}
		for _, o := range a.Options {
			if norm(o.Label) == norm(label) {
				return o.Label, true
			}
		}
		return label, true
	}
	return "", false
}

func (f *Functions) answerAsk(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask    string `json:"ask"`
		Option string `json:"option"`
		Text   string `json:"text"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask is required, with option or text")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	act := Act{Ask: id, Outcome: "answered", ExpectedEditedAt: f.revision(&a, call)}
	text := strings.TrimSpace(args.Text)
	var labels []string
	if label, ok := verdict(&a, args.Option); ok && a.Kind == "approval" {
		labels = []string{label}
	} else if labels, err = matchOptions(a.Options, args.Option); err != nil {
		return refused(err.Error())
	}
	if len(labels) == 0 && text == "" {
		return refused("Give the option Sami chose, or the answer in words.")
	}
	if a.Kind == "approval" {
		if len(labels) == 1 {
			act.Outcome = outcomes[norm(labels[0])]
		}
		if len(labels) != 1 || act.Outcome == "" || a.Approval == nil {
			return refused("An approval takes one option, approve or request changes.")
		}
	}
	if a.State == "answered" {
		if act.Replaces, err = f.cfg.Dispatch.standingAct(ctx, id); err != nil {
			return failed(err)
		}
	}
	said := strings.Join(labels, " and ")
	if text != "" {
		said = strings.TrimSpace(said + ": " + text)
	}
	title, body := Plain(a.Title()), ""
	if text != "" {
		body = f.signed(text)
	}
	if a.Kind != "approval" {
		act.Selected, act.Text = labels, body
	} else {
		act.Reason = body
		if act.Replaces == "" {
			for _, d := range a.Approval.Docs() {
				act.Artifacts = append(act.Artifacts, ActDocument{ID: d.ArtifactID, Version: d.Version})
			}
		}
	}
	return f.write(ctx, call, title, "answered "+strings.TrimPrefix(said, ": "),
		map[string]any{"ask": title, "answered": labels, "text": text}, false,
		func(ctx context.Context) error { return f.cfg.Dispatch.Decide(ctx, &act) })
}

func (f *Functions) declineAsk(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask  string `json:"ask"`
		Note string `json:"note"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask is required")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	note := strings.TrimSpace(args.Note)
	if note != "" {
		note = f.signed(note)
	}
	title := Plain(a.Title())
	act := Act{Ask: id, Outcome: "declined", Reason: note, ExpectedEditedAt: f.revision(&a, call)}
	return f.write(ctx, call, title, "declined the ask", map[string]any{"declined": title}, false,
		func(ctx context.Context) error { return f.cfg.Dispatch.Decide(ctx, &act) })
}

// maxRead is the most of an API answer the voice reads, in characters.
const maxRead = 12000

func (f *Functions) dispatchAPI(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	}
	if err := decode(call, &args); err != nil {
		return refused("method and path are required")
	}
	// The client parses the address with url.Parse too. ParseRequestURI keeps
	// a # in the path, where the request ends before it.
	request, err := url.Parse(args.Path)
	if err != nil {
		return refused("path is not a valid API request path")
	}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	route := path.Clean(request.Path)
	served := func(route string) bool { return route == "/api/v2" || strings.HasPrefix(route, "/api/v2/") }
	// The path is sent as it is written, and read by Dispatch with each %2f and
	// %2e in its place.
	if !strings.HasPrefix(args.Path, "/api/") || !served(route) || !served(path.Clean(request.EscapedPath())) {
		return refused("The path must begin with /api/v2/. Find the route with dispatch_routes, or use file_issue to file an issue.")
	}
	if method == http.MethodPost && route == "/api/v2/issues" {
		return refused("Use file_issue to file an issue.")
	}
	// The body comes as JSON text in a string, or as the JSON itself.
	body := args.Body
	var text string
	if json.Unmarshal(body, &text) == nil {
		body = json.RawMessage(text)
	}
	if len(body) > 0 && !json.Valid(body) {
		return refused("body is not JSON")
	}
	if method == http.MethodGet {
		answer, err := f.cfg.Dispatch.API(ctx, method, args.Path, nil)
		if err != nil {
			return failed(err)
		}
		return tools.Result{Status: tools.StatusOK, Output: cut(string(answer), maxRead)}
	}
	out := map[string]any{}
	return f.write(ctx, call, args.Path, method+" "+cut(string(body), 200), out, method == http.MethodDelete, func(ctx context.Context) error {
		answer, err := f.cfg.Dispatch.API(ctx, method, args.Path, body)
		out["answer"] = cut(string(answer), 3000)
		return err
	})
}

// route is one route of Dispatch's API, as its index describes it.
type route struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Description string `json:"description"`
}

func (f *Functions) dispatchRoutes(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Query string `json:"query"`
	}
	if err := decode(call, &args); err != nil {
		return refused("query is required")
	}
	f.mu.Lock()
	routes := f.routes
	f.mu.Unlock()
	if routes == nil {
		var err error
		routes, err = dispatch.ReadList(ctx, "/api/v2", func(r *route) string { return r.Method + " " + r.Path }, f.cfg.Dispatch.reader("routes"))
		if err != nil {
			return failed(err)
		}
		f.mu.Lock()
		f.routes = routes
		f.mu.Unlock()
	}
	words := strings.Fields(norm(args.Query))
	// "an" says nothing beside a longer word. Alone, "pr" is a word of its own
	// and not the start of "priority".
	if long := slices.DeleteFunc(slices.Clone(words), func(w string) bool { return len(w) < 3 }); len(long) > 0 {
		words = long
	}
	has := func(text, w string) bool {
		if len(w) < 3 {
			return slices.Contains(strings.Fields(text), w)
		}
		return strings.Contains(text, w)
	}
	type hit struct {
		route
		score int
	}
	var hits []hit
	for _, r := range routes {
		// The path and the first sentence say what a route does; the rest
		// of a description holds its refusals.
		path, first := norm(strings.ReplaceAll(r.Path, "/", " ")), norm(cut(r.Description, 200))
		score := 0
		for _, w := range words {
			if has(path, w) {
				score += 3
			}
			if has(first, w) {
				score += 2
			}
		}
		if score > 0 {
			hits = append(hits, hit{route{r.Method, r.Path, cut(r.Description, 900)}, score})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return b.score - a.score })
	out := []route{}
	for _, h := range hits[:min(len(hits), 6)] {
		out = append(out, h.route)
	}
	return jsonOut(tools.StatusOK, map[string]any{"routes": out})
}
