package phone

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// writeWait bounds one write, its second try included.
const writeWait = 30 * time.Second

// signature ends each text written for Sami: the reader knows the words
// were heard, and that one can be misheard.
const signature = "(Sami, by voice)"

// written is one write made.
type written struct {
	ID    string // w1, w2, … in the order made
	Kind  string // the function that made it
	Title string // what it is on, or who it is to
	Text  string
	// comment is the id of a comment made; session and message are a
	// message's.
	comment, session, message string
	undone                    bool
	// deletes says that the write deletes: once it may have been made, a
	// second try that finds nothing to delete says that it was.
	deletes bool
}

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

// write makes a write with send and gives the voice its result: what
// Dispatch did, or why it did nothing. The write is Sami's from the moment
// they ask for it, so neither the engine's withdrawal of the call (Sami
// speaks on) nor the end of the phone call stops it: send's context is its
// own. A write with no clear answer is sent once more under the same
// Idempotency-Key, which Dispatch makes once. out holds what the voice
// reads of a write made; w's id is added to it, as act.
func (f *Functions) write(call *tools.Call, w *written, out map[string]any, send func(context.Context) error) tools.Result {
	ctx, cancel := context.WithTimeout(WithIdempotencyKey(context.Background(), uuid.NewString()), writeWait)
	defer cancel()
	err := send(ctx)
	if unclear(err) {
		f.cfg.Audit.Write(call.ID, "send_again", map[string]any{"function": call.Name, "error": err.Error()})
		time.Sleep(300 * time.Millisecond)
		err = send(ctx)
		if s := StatusOf(err); w.deletes && (s == http.StatusNotFound || s == http.StatusConflict || s == http.StatusGone) {
			err = nil
		}
	}
	w.Kind = call.Name
	n := Note{Kind: "sent", Title: w.Title, Text: w.Text}
	if err == nil {
		f.mu.Lock()
		w.ID = "w" + strconv.Itoa(len(f.written)+1)
		f.written = append(f.written, w)
		f.mu.Unlock()
		out["done"], out["act"] = true, w.ID
		f.note(&n)
		return jsonOut(tools.StatusOK, out)
	}
	status, why := tools.StatusRefused, ""
	var h *HTTPError
	switch {
	case unclear(err):
		n.Kind, status = "unknown", tools.StatusUnknown
		why = "Dispatch gave no clear answer, so it may or may not have been made: read it back to find out. " + err.Error()
	case errors.As(err, &h) && h.Status == http.StatusConflict && strings.Contains(h.Code, "EDIT"):
		n.Kind = "failed"
		why = "Not done: the ask changed since you read it. Call read_ask, tell Sami what it says now, and do what they say then."
	default:
		n.Kind = "failed"
		why = "Not done: " + err.Error()
		if h != nil && len(h.Body) > len(h.Message)+100 {
			why += " The whole answer: " + h.Body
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
	// The answer is bound to the ask as Sami was told it: Dispatch refuses
	// it if the ask was edited since. A read that runs beside this one does
	// not count: Sami has not heard it.
	f.mu.Lock()
	snap, told := f.snaps[id]
	f.mu.Unlock()
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	editedAt := a.EditedAt
	if told {
		editedAt = snap.EditedAt
	}
	var replaces *string
	if a.State == "answered" && a.Answer != nil {
		replaces = a.Answer.At
	}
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
	said := strings.Join(labels, " and ")
	if text != "" {
		said = strings.TrimSpace(said + ": " + text)
	}
	title, body := Plain(a.Title()), ""
	if text != "" {
		body = signed(text)
	}
	return f.write(call, &written{Title: title, Text: "answered " + strings.TrimPrefix(said, ": ")},
		map[string]any{"ask": title, "answered": labels, "text": text},
		func(ctx context.Context) error {
			return f.cfg.Dispatch.Answer(ctx, id, labels, body, editedAt, replaces)
		})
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
	return f.write(call, &written{Title: title, Text: "declined the ask"}, map[string]any{"declined": title},
		func(ctx context.Context) error { return f.cfg.Dispatch.Decline(ctx, id, note) })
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
	body := strings.TrimSpace(args.Body)
	w := &written{Title: title, Text: "commented: " + body}
	return f.write(call, w, map[string]any{"commented_on": title, "issue": on}, func(ctx context.Context) error {
		id, err := f.cfg.Dispatch.Comment(ctx, on, signed(body), askID, strings.TrimSpace(args.ReplyTo))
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
	var w *written
	for _, x := range slices.Backward(f.written) {
		if act == "" && !x.undone && (x.comment != "" || x.message != "") || act != "" && x.ID == act {
			w = x
			break
		}
	}
	undone := w != nil && w.undone
	takes := w != nil && !undone && (w.comment != "" || w.message != "")
	if takes {
		w.undone = true // at once, so that two undos take back two writes
	}
	f.mu.Unlock()
	switch {
	case w == nil:
		return refused("There is no comment or message of this voice's to take back.")
	case undone:
		return refused("It was already taken back.")
	case !takes:
		return refused("Only a comment or a message can be taken back. An answer to a question can be changed: call answer_ask again. To stop what an approval began, tell the agent.")
	}
	d := f.cfg.Dispatch
	r := f.write(call, &written{Title: w.Title, Text: "took back: " + w.Text, deletes: w.comment != ""}, map[string]any{"took_back": w.Text, "on": w.Title}, func(ctx context.Context) error {
		if w.comment != "" {
			return d.DeleteComment(ctx, w.comment)
		}
		sent, err := d.SendToAgent(ctx, w.session, signed(withdrawText), "steer", w.message)
		if err == nil && sent.State == "failed" {
			return &undelivered{cut(Plain(sent.Error), 200)}
		}
		return err
	})
	if r.Status != tools.StatusOK {
		f.mu.Lock()
		w.undone = false
		f.mu.Unlock()
	}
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
	if err := decode(call, &args); err != nil || !strings.HasPrefix(args.Path, "/api/") {
		return refused("method and path are required, the path beginning with /api/")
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
	method := strings.ToUpper(strings.TrimSpace(args.Method))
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
		answer, err := f.cfg.Dispatch.API(ctx, http.MethodGet, "/api/v1", nil)
		if err != nil {
			return failed(err)
		}
		var index struct {
			Routes []route `json:"routes"`
		}
		if err := json.Unmarshal(answer, &index); err != nil {
			return failed(err)
		}
		routes = index.Routes
		f.mu.Lock()
		f.routes = routes
		f.mu.Unlock()
	}
	words := strings.Fields(norm(args.Query))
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
			if strings.Contains(path, w) {
				score += 3
			}
			if strings.Contains(first, w) {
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
