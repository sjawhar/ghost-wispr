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

// signature ends each text written for Sami: the reader knows the words
// were heard, and that one can be misheard.
const signature = "(Sami, by voice)"

// written is one write the voice asked for.
type written struct {
	ID    string // w1, w2, … in the order asked for
	Kind  string // the function that made it
	Title string // what it is on, or who it is to
	Text  string
	call  *tools.Call
	// comment is the id of a comment made; session and message are a
	// message's.
	comment, session, message string
	// state is "" while the write is under way, and its fields above are
	// then its own goroutine's; after that it is how the write ended.
	state writeState
	// waits says why the agent a message went to did not have it when it
	// was sent.
	waits string
	// undone is set as an undo of it begins, and unset if that undo fails;
	// undo is that undo, once it is done.
	undone bool
	undo   *written
	// deletes says that the write deletes: Dispatch makes no second answer
	// for it from the Idempotency-Key.
	deletes bool
}

// writeState is how a write ended.
type writeState string

const (
	writeDone    writeState = "done"
	writeFailed  writeState = "failed"
	writeUnknown writeState = "unknown"
)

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

// write makes a write with send and gives the voice its result: what
// Dispatch did, or why it did nothing. The write is Sami's from the moment
// they ask for it, so neither the engine's withdrawal of the call (Sami
// speaks on) nor the end of the phone call stops it: send's context is its
// own. A write with no clear answer is sent once more under the same
// Idempotency-Key, which Dispatch makes once. out holds what the voice
// reads of a write made; w's id is added to it, as act.
func (f *Functions) write(call *tools.Call, w *written, out map[string]any, send func(context.Context) error) tools.Result {
	place := f.order(call)
	f.mu.Lock()
	w.ID, w.Kind, w.call = place.ID, place.Kind, call
	f.written[slices.Index(f.written, place)] = w
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(WithIdempotencyKey(context.Background(), uuid.NewString()), writeWait)
	defer cancel()
	err := send(ctx)
	unknown := unclear(err)
	if unknown {
		f.cfg.Audit.Write(call.ID, "send_again", map[string]any{"function": call.Name, "error": err.Error()})
		time.Sleep(300 * time.Millisecond)
		err = send(ctx)
		if w.deletes && gone(err) {
			err = nil
		}
		// A refusal is the last word on a write under a key. It leaves open
		// whether the first try of a delete was made.
		unknown = unclear(err) || err != nil && w.deletes
	}
	state := writeDone
	switch {
	case unknown:
		state = writeUnknown
	case err != nil:
		state = writeFailed
	}
	f.mu.Lock()
	w.state = state
	f.mu.Unlock()
	n := Note{Kind: "sent", Title: w.Title, Text: w.Text, Waits: w.waits}
	if err == nil {
		out["done"], out["act"] = true, w.ID
		if w.waits != "" {
			out["not_delivered_yet"] = w.waits
		}
		f.note(&n)
		return jsonOut(tools.StatusOK, out)
	}
	status, why := tools.StatusRefused, ""
	var h *HTTPError
	switch {
	case unknown:
		n.Kind, status = "unknown", tools.StatusUnknown
		why = "Dispatch gave no clear answer, so it may or may not have been made: read it back to find out. " + err.Error()
	case errors.As(err, &h) && h.Route == actRoute && slices.Contains(movedOn, h.Code):
		n.Kind = "failed"
		why = "Not done: the ask changed since you read it. Call read_ask, tell Sami what it says now, and do what they say then."
	default:
		n.Kind = "failed"
		why = "Not done: " + err.Error()
		if h != nil && h.More != "" {
			why += " The answer also holds: " + h.More
		}
	}
	n.Text = why
	f.note(&n)
	return jsonOut(status, map[string]any{"done": false, "error": why})
}

// signed is text as it is written to Dispatch.
func signed(text string) string {
	if text == "" {
		return signature
	}
	return text + "\n\n" + signature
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
		body = signed(text)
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
	return f.write(call, &written{Title: title, Text: "answered " + strings.TrimPrefix(said, ": ")},
		map[string]any{"ask": title, "answered": labels, "text": text},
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
		note = signed(note)
	}
	title := Plain(a.Title())
	act := Act{Ask: id, Outcome: "declined", Reason: note, ExpectedEditedAt: f.revision(&a, call)}
	return f.write(call, &written{Title: title, Text: "declined the ask"}, map[string]any{"declined": title},
		func(ctx context.Context) error { return f.cfg.Dispatch.Decide(ctx, &act) })
}

func (f *Functions) comment(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Issue   string `json:"issue"`
		Ask     string `json:"ask"`
		ReplyTo string `json:"reply_to"`
		Body    string `json:"body"`
	}
	if err := decode(call, &args); err != nil || strings.TrimSpace(args.Body) == "" {
		return refused("body is required, with issue or ask")
	}
	on, askID := strings.ToUpper(strings.TrimSpace(args.Issue)), ""
	title := on
	if args.Ask != "" {
		id, err := f.askID(args.Ask)
		if err != nil {
			return refused(err.Error())
		}
		a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
		if err != nil {
			return failed(err)
		}
		on, askID, title = a.IssueKey, id, Plain(a.Title())
		if on == "" {
			return refused("This ask is on a project's document, where comment does not reach. Send what Sami says to the agent that asked, with tell_agent.")
		}
	}
	if on == "" {
		return refused("Give the issue's key, or the ask.")
	}
	replyTo := strings.TrimSpace(args.ReplyTo)
	if askID == "" && replyTo != "" {
		issue, err := f.cfg.Dispatch.commentIssue(ctx, replyTo)
		if err != nil {
			return failed(err)
		}
		if issue != on {
			return refused("That comment is not on " + on + ", so nothing was written. Read the issue again and reply to one of its comments.")
		}
	}
	body := strings.TrimSpace(args.Body)
	w := &written{Title: title, Text: "commented: " + body}
	return f.write(call, w, map[string]any{"commented_on": title, "issue": on}, func(ctx context.Context) error {
		id, err := f.cfg.Dispatch.Comment(ctx, on, signed(body), askID, replyTo)
		w.comment = id
		return err
	})
}

func (f *Functions) createIssue(_ context.Context, call *tools.Call) tools.Result {
	var args NewIssue
	if err := decode(call, &args); err != nil || args.Project == "" || args.Title == "" || args.Body == "" {
		return refused("project, title and body are required")
	}
	out := map[string]any{"title": args.Title}
	args.Body = signed(strings.TrimSpace(args.Body))
	w := &written{Title: args.Title, Text: "created the issue"}
	return f.write(call, w, out, func(ctx context.Context) error {
		key, err := f.cfg.Dispatch.CreateIssue(ctx, &args)
		out["issue"] = key
		return err
	})
}

// out is w as the voice reads it, to know which write undo means.
func (w *written) out() map[string]string {
	return map[string]string{"act": w.ID, "function": w.Kind, "on": w.Title, "what": cut(w.Text, 200)}
}

// begin says that the call session starts: it is the next of the
// conversation before it, which it resumes, or the first of a new one.
func (f *Functions) begin(session string, resumes bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !resumes {
		f.talk = nil
	}
	f.talk = append(f.talk, session)
}

// sent is the program's own record of the conversation's writes: the engine
// forgets the oldest turns of a long call.
func (f *Functions) sent(_ context.Context, _ *tools.Call) tools.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	writes := []map[string]string{}
	for _, w := range f.written {
		// A call's last writes may be asked for as the next call is on.
		if !slices.Contains(f.talk, w.call.SessionID) {
			continue
		}
		if w.state == "" {
			writes = append(writes, map[string]string{"act": w.ID, "function": w.Kind, "state": "still being made"})
			continue
		}
		out := w.out()
		out["state"] = string(w.state)
		switch {
		case w.undo != nil && w.undo.waits != "":
			out["state"] = "taken back, but the agent did not have the word of it when it was sent: " + w.undo.waits
		case w.undo != nil:
			out["state"] = "taken back"
		case w.undone:
			out["state"] = "being taken back"
		case w.waits != "":
			out["state"] += ", but the agent did not have it when it was sent: " + w.waits
		}
		writes = append(writes, out)
	}
	return jsonOut(tools.StatusOK, map[string]any{"writes": writes})
}

// withdrawText is what an undo tells an agent a message went to.
const withdrawText = "Ignore my last message: I took it back."

func (f *Functions) undo(_ context.Context, call *tools.Call) tools.Result {
	var args struct {
		Act string `json:"act"`
	}
	if err := decode(call, &args); err != nil {
		return refused("act is the act of a write, such as w2")
	}
	act := strings.ToLower(strings.TrimSpace(args.Act))
	f.mu.Lock()
	// The last write is the last one asked for before this undo.
	before := f.written
	if i := slices.IndexFunc(before, func(x *written) bool { return x.call == call }); i >= 0 {
		before = before[:i]
	}
	var w *written
	for _, x := range slices.Backward(before) {
		if act == "" && x.Kind != "undo" && !x.undone || act != "" && x.ID == act {
			w = x
			break
		}
	}
	var why string
	switch {
	case w == nil:
		why = "There is nothing to take back."
	case w.undone:
		why = "It was already taken back."
	case w.state == "":
		why = "It is still being made. Call undo again once its result came."
	case w.state == writeFailed:
		why = "It was not done, so there is nothing to take back."
	case w.state == writeUnknown:
		why = "It is not known whether it was made. Read it back first."
	case w.comment == "" && w.message == "":
		why = "undo takes back only a comment or a message. To change the answer to a question, call answer_ask again. To stop what an approval began, tell the agent. Reverse anything else with the function or the Dispatch route that changes it."
	default:
		w.undone = true // at once, so that two undos take back two writes
	}
	if why != "" {
		out := map[string]any{"done": false, "error": "Nothing was taken back. " + why}
		if w != nil {
			out["write"] = w.out()
		}
		earlier := []map[string]string{}
		for _, x := range slices.Backward(before) {
			if x != w && !x.undone && x.state == writeDone && (x.comment != "" || x.message != "") && len(earlier) < 5 {
				earlier = append(earlier, x.out())
			}
		}
		if len(earlier) > 0 {
			out["can_be_taken_back"] = earlier
		}
		f.mu.Unlock()
		return jsonOut(tools.StatusRefused, out)
	}
	f.mu.Unlock()
	d := f.cfg.Dispatch
	back := &written{Title: w.Title, Text: "took back: " + w.Text, deletes: w.comment != ""}
	r := f.write(call, back, map[string]any{"took_back": w.Text, "on": w.Title}, func(ctx context.Context) error {
		if w.comment != "" {
			return d.DeleteComment(ctx, w.comment)
		}
		sent, err := d.SendToAgent(ctx, w.session, signed(withdrawText), "steer", w.message)
		if err != nil {
			return err
		}
		back.waits, err = reached(sent)
		return err
	})
	f.mu.Lock()
	if w.undone = r.Status == tools.StatusOK; w.undone {
		w.undo = back
	}
	f.mu.Unlock()
	return r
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
		return refused("The path must begin with /api/v2/. Find the route with dispatch_routes.")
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
	w := &written{Title: args.Path, Text: method + " " + cut(string(body), 200), deletes: method == http.MethodDelete}
	return f.write(call, w, out, func(ctx context.Context) error {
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
