package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Note is something the functions learned outside a call: a queued write
// sent or failed, or an agent's reply. The call shows it on the page and
// tells the engine.
type Note struct {
	Kind    string    `json:"kind"` // sent, failed, unknown, agent_reply
	Act     string    `json:"act,omitempty"`
	Ask     string    `json:"ask,omitempty"` // the ask id of a queued write
	Title   string    `json:"title,omitempty"`
	Text    string    `json:"text"`
	Session string    `json:"session,omitempty"`
	At      time.Time `json:"at"`
}

// FunctionsConfig is what the phone's functions use.
type FunctionsConfig struct {
	// Set is the function set (internal/voice/tools) built with only its
	// Dispatch reader: dispatch_search, dispatch_read and people. nil
	// declares none of them.
	Set      *tools.Set
	Dispatch *Dispatch
	// GitHub, when set, declares github_pull, github_file and
	// github_job_log.
	GitHub *GitHub
	Audit  *Audit
	// QueueWait is how long a queued write waits; 0 is QueueWait.
	QueueWait time.Duration
	// ReplyPoll is how often an agent's reply is looked for, ReplyWatch for
	// how long after the message; 0 is 10 s and 30 minutes.
	ReplyPoll, ReplyWatch time.Duration
	// ReadOnly declares no function that writes or sends: no answer,
	// review, decline, comment, message or undo, from the phone or the set.
	ReadOnly bool
	Logf     func(string, ...any)
}

// handler is one phone function.
type handler struct {
	function tools.Function
	run      func(context.Context, *tools.Call) tools.Result
}

// askSnap is an ask as the voice last read it to the model: what Sami was
// told. A write on the ask is bound to it, and refused when the ask has
// changed since.
type askSnap struct {
	EditedAt         *string
	Labels           []string
	RequestedVersion int
	// Docs is each document an approval asks to approve, at the version
	// asked when it was read.
	Docs []ApprovalDoc
	// Full is set by read_ask: Sami was told the whole ask, an approval's
	// documents and what changed.
	Full bool
}

// sameDocs holds when a and b ask to approve the same documents at the
// same versions, in any order.
func sameDocs(a, b []ApprovalDoc) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.ContainsFunc(b, func(y ApprovalDoc) bool {
			return y.ArtifactID == x.ArtifactID && y.RequestedVersion == x.RequestedVersion
		}) {
			return false
		}
	}
	return true
}

func sameEdit(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// changedSince says how the ask changed since snap, or "".
func changedSince(snap askSnap, a *Ask) string {
	if !sameEdit(snap.EditedAt, a.EditedAt) {
		return "The ask was edited since it was read to Sami. Call read_ask and tell him what it says now before he decides."
	}
	if snap.RequestedVersion > 0 && a.Approval != nil && a.Approval.RequestedVersion != snap.RequestedVersion {
		return "A newer version was posted for approval since it was read to Sami. Call read_ask and tell him what changed before he decides."
	}
	if len(snap.Docs) > 0 && a.Approval != nil && !sameDocs(snap.Docs, a.Approval.Docs()) {
		return "The documents this approval asks for changed since it was read to Sami. Call read_ask and tell him what it asks now before he decides."
	}
	return ""
}

// stillOpen says why a queued write on ask a must not leave now, or "": the
// ask closed, or changed since snap.
func stillOpen(snap askSnap, a *Ask) string {
	if a.State != "" && a.State != "open" {
		return "the ask is " + a.State + " now"
	}
	return changedSince(snap, a)
}

// snapshot is the ask as last read to the model.
func (f *Functions) snapshot(id string) (askSnap, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.snaps[id]
	return s, ok
}

// act is a write made at once: a comment or a message.
type act struct {
	ID, Kind, Target, Title, Text string
	CommentID, MessageID          string
	Session                       string
	At                            time.Time
	Undone                        bool
	undoing                       bool // an undo of it is on its way
}

// runningCall is a function call begun and not ended.
type runningCall struct {
	ctx    context.Context
	cancel context.CancelFunc
	taken  bool // Run took it
}

// Functions is what the phone voice can call: the function set's Dispatch
// reads and the phone's Inbox functions, declared to the engine as one list.
type Functions struct {
	cfg      FunctionsConfig
	handlers map[string]handler
	queue    *Queue
	logf     func(string, ...any)

	mu      sync.Mutex
	running map[string]*runningCall
	// done is each call id that ran, was refused or was cancelled: the
	// same id is not run again.
	done      map[string]bool
	missed    []Note            // failures no call was there to hear
	refs      map[string]string // ask ref (a1) to ask id
	ids       map[string]string // ask id to ref
	snaps     map[string]askSnap
	acts      []*act
	nComments int
	nMessages int
	replies   []Note
	seen      map[string]bool // reply ids already noted
	listeners map[int]func(*Note)
	nListen   int
	ctx       context.Context
	stop      context.CancelFunc
}

// NewFunctions returns the phone's functions.
func NewFunctions(cfg FunctionsConfig) *Functions {
	f := &Functions{
		cfg: cfg, handlers: map[string]handler{}, running: map[string]*runningCall{}, done: map[string]bool{},
		refs: map[string]string{}, ids: map[string]string{}, snaps: map[string]askSnap{}, seen: map[string]bool{}, listeners: map[int]func(*Note){},
		logf: cfg.Logf,
	}
	if f.logf == nil {
		f.logf = logf
	}
	if f.cfg.ReplyPoll == 0 {
		f.cfg.ReplyPoll = 10 * time.Second
	}
	if f.cfg.ReplyWatch == 0 {
		f.cfg.ReplyWatch = 30 * time.Minute
	}
	f.ctx, f.stop = context.WithCancel(context.Background())
	f.queue = NewQueue(cfg.QueueWait, f.queueDone)
	f.register()
	return f
}

// Queue is the functions' send queue.
func (f *Functions) Queue() *Queue { return f.queue }

const noArgs = `{"type":"object","properties":{},"additionalProperties":false}`

// schema is a JSON schema of an object of string properties, the named
// ones required. Only keywords a Gemini think entry carries are used
// (dgagent.GeminiKeywords): no arrays, no enums.
func schema(properties, required string) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{` + properties + `},"required":[` + required + `],"additionalProperties":false}`)
}

func (f *Functions) register() {
	add := func(name, description string, params json.RawMessage, writes bool, run func(context.Context, *tools.Call) tools.Result) {
		if writes && f.cfg.ReadOnly {
			return
		}
		f.handlers[name] = handler{function: tools.Function{Name: name, Description: description, Parameters: params, Writes: writes}, run: run}
	}
	if f.cfg.Dispatch != nil {
		add("inbox", "List the asks that wait on Sami in his Dispatch Inbox, most urgent first. Each ask has a ref (a1, a2, …) for the other functions; never say a ref, an id or a link aloud. An ask marked changed_since_read changed since it was read to Sami: call read_ask and tell him what it says now before he decides on it.", json.RawMessage(noArgs), false, f.inbox)
		add("read_ask", "Read one ask in full: its question, its options with what each does, who asks and their session, its thread, the pull requests it names, and for an approval every document it asks to approve with its version, and what changed since the version Sami approved.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox, such as a2"}`, `"ask"`), false, f.readAsk)
		add("answer_ask", "Answer a question ask with Sami's choice. option is the exact label of the option he chose, or its number; text is his own words when he gave any; one of the two is needed. The answer is queued and sent "+f.queue.Wait().String()+" after you finish saying what you did; undo until then cancels it. After the call, say in one short sentence which ask you answered and how.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"option":{"type":"string","description":"The chosen option's exact label or number; separate several with |"},"text":{"type":"string","description":"Sami's own words for the answer, if he gave any"}`, `"ask"`), true, f.answerAsk)
		add("review", "Approve an approval ask (decision approve), or request changes to it (decision request_changes, with reason: what Sami wants changed, in his words). The verdict is on every document the ask holds: name them all to Sami first (read_ask). The review is queued and sent "+f.queue.Wait().String()+" after you finish saying what you did; undo until then cancels it.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"decision":{"type":"string","description":"approve or request_changes"},"reason":{"type":"string","description":"Sami's words; required to request changes"}`, `"ask","decision"`), true, f.review)
		add("decline_ask", "Decline an ask: it closes with no answer, and the asking agent decides without one. Queued and sent "+f.queue.Wait().String()+" after you finish saying what you did; undo until then cancels it.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"note":{"type":"string","description":"Sami's words, if any"}`, `"ask"`), true, f.declineAsk)
		add("comment", "Write a comment on an issue as Sami, at once. body is what he asked to say, in plain words. Say after the call that it is posted; undo deletes it.", schema(`"issue":{"type":"string","description":"The issue key, from read_ask's issue_key"},"body":{"type":"string"}`, `"issue","body"`), true, f.comment)
		add("ask_agent", "Ask an agent session a question as Sami, at once: a side question; its reply comes later as a note. target is the session id, from read_ask's asked_by_session. Undo deletes the message.", schema(`"target":{"type":"string","description":"The session id"},"text":{"type":"string"}`, `"target","text"`), true, f.askAgent)
		add("tell_agent", "Tell an agent session to do something, as Sami, at once: it steers the session's work. target is the session id, from read_ask's asked_by_session. Undo deletes the message.", schema(`"target":{"type":"string","description":"The session id"},"text":{"type":"string"}`, `"target","text"`), true, f.tellAgent)
		add("agent_replies", "Read the replies agents sent to the messages Sami sent from this voice.", json.RawMessage(noArgs), false, f.agentReplies)
		add("undo", "Take back Sami's last write, or the one act names: q1 and so on for a queued answer, review or decline (cancelled before it is sent), c1 for a comment (deleted), m1 for a message (deleted or withdrawn).", schema(`"act":{"type":"string","description":"The act from the write's result; empty for the last write"}`, ``), true, f.undo)
	}
	if f.cfg.GitHub != nil {
		add("github_pull", "Read a GitHub pull request: title, state, body, each reviewer's latest verdict and words, and its checks with the failing ones. repo is owner/name.", schema(`"repo":{"type":"string"},"number":{"type":"integer","minimum":1}`, `"repo","number"`), false, f.githubPull)
		add("github_file", "Read a file of a GitHub repository at ref (a branch, tag or commit; empty for the default branch).", schema(`"repo":{"type":"string"},"path":{"type":"string"},"ref":{"type":"string"}`, `"repo","path"`), false, f.githubFile)
		add("github_job_log", "Read the end of a CI job's log. job is failing[].job of github_pull.", schema(`"repo":{"type":"string"},"job":{"type":"integer","minimum":1}`, `"repo","job"`), false, f.githubJobLog)
	}
}

// Functions declares the set's functions and the phone's, ordered by name.
func (f *Functions) Functions() []tools.Function {
	var out []tools.Function
	if f.cfg.Set != nil {
		for _, fn := range f.cfg.Set.Functions() {
			if _, mine := f.handlers[fn.Name]; !mine && (!fn.Writes || !f.cfg.ReadOnly) {
				out = append(out, fn)
			}
		}
	}
	for _, h := range f.handlers {
		out = append(out, h.function)
	}
	slices.SortFunc(out, func(a, b tools.Function) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// readOnlyRefusal is the result of a write call when the voice only reads.
const readOnlyRefusal = "This voice only reads for now. Say in one short sentence that it cannot do that yet, and that Sami can do it in Dispatch."

// phoneWrites are the phone's functions that write or send, which a voice
// that only reads does not declare.
var phoneWrites = map[string]bool{"answer_ask": true, "review": true, "decline_ask": true, "comment": true, "ask_agent": true, "tell_agent": true, "undo": true}

// setWrites reports whether the set declares name as a function that writes.
func (f *Functions) setWrites(name string) bool {
	if f.cfg.Set == nil {
		return false
	}
	for _, fn := range f.cfg.Set.Functions() {
		if fn.Name == name {
			return fn.Writes
		}
	}
	return false
}

// Writes reports whether the function name writes or sends.
func (f *Functions) Writes(name string) bool {
	for _, fn := range f.Functions() {
		if fn.Name == name {
			return fn.Writes
		}
	}
	return false
}

// Labels is each ask's option labels, as last read to the model, by ask id.
func (f *Functions) Labels() map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]string, len(f.snaps))
	for id, s := range f.snaps {
		out[id] = slices.Clone(s.Labels)
	}
	return out
}

// AskOf is the id of the ask a write call acted on, or "" for a write on no
// ask (a comment or a message) or one whose ask does not resolve.
func (f *Functions) AskOf(call *tools.Call, _ tools.Result) string {
	var args struct {
		Ask string `json:"ask"`
	}
	if decode(call, &args) != nil || strings.TrimSpace(args.Ask) == "" {
		return ""
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return ""
	}
	return id
}

// Begin registers call id as the engine gives it, before anything runs it:
// a cancel that comes before Run starts still stops it. It refuses an id
// that was begun, run, refused or cancelled before, so one call is never
// made twice.
func (f *Functions) Begin(ctx context.Context, id string) bool {
	if id == "" {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done[id] || f.running[id] != nil {
		return false
	}
	c, cancel := context.WithCancel(ctx)
	f.running[id] = &runningCall{ctx: c, cancel: cancel}
	return true
}

// take is the context a run of call id runs under, registering the call
// when no Begin did, or why it must not run.
func (f *Functions) take(ctx context.Context, id string) (context.Context, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == "" {
		return ctx, "" // a call with no id cannot be cancelled or repeated
	}
	r := f.running[id]
	switch {
	case r != nil && !r.taken:
		r.taken = true
	case r != nil || f.done[id]:
		return nil, "A function call with this id was already run or cancelled."
	default:
		c, cancel := context.WithCancel(ctx)
		r = &runningCall{ctx: c, cancel: cancel, taken: true}
		f.running[id] = r
	}
	return r.ctx, ""
}

// finish ends call id: it is done, and never runs again.
func (f *Functions) finish(id string) {
	f.mu.Lock()
	r := f.running[id]
	delete(f.running, id)
	if id != "" {
		f.done[id] = true
	}
	f.mu.Unlock()
	if r != nil {
		r.cancel()
	}
}

// Refuse ends a begun call without running it, and records why.
func (f *Functions) Refuse(call *tools.Call, why string) tools.Result {
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	f.cfg.Audit.Write(call.ID, "write_refused", map[string]any{"function": call.Name, "why": why})
	f.finish(call.ID)
	r := refused(why)
	f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": r.Output})
	return r
}

// Run runs a call and records it and its result in the audit log.
func (f *Functions) Run(ctx context.Context, call *tools.Call) tools.Result {
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	ctx, why := f.take(ctx, call.ID)
	if why != "" {
		r := refused(why)
		f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": r.Output})
		return r
	}
	defer f.finish(call.ID)
	var r tools.Result
	h, mine := f.handlers[call.Name]
	switch {
	case mine:
		r = h.run(ctx, call)
	case f.cfg.ReadOnly && (phoneWrites[call.Name] || f.setWrites(call.Name)):
		r = tools.Result{Status: tools.StatusRefused, Output: readOnlyRefusal}
	case f.cfg.Set != nil:
		r = f.cfg.Set.Run(ctx, *call)
	default:
		r = jsonOut(tools.StatusError, map[string]string{"error": "no function " + call.Name})
	}
	f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": cut(r.Output, 4000)})
	return r
}

// Cancel withdraws a call: a write at once not yet sent is not made, and a
// write not yet queued is not queued. A queued write stays queued: only
// undo cancels it. A call cancelled before it was begun never runs.
func (f *Functions) Cancel(id string) {
	f.mu.Lock()
	r := f.running[id]
	if r == nil && id != "" {
		f.done[id] = true
	}
	f.mu.Unlock()
	if r != nil {
		r.cancel()
	}
	if f.cfg.Set != nil {
		f.cfg.Set.Cancel(id)
	}
}

// Listen calls fn with each note until remove, first with each failure no
// call was there to hear.
func (f *Functions) Listen(fn func(*Note)) (remove func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nListen++
	id := f.nListen
	f.listeners[id] = fn
	if missed := f.missed; len(missed) > 0 {
		f.missed = nil
		go func() {
			for i := range missed {
				fn(&missed[i])
			}
		}()
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.listeners, id)
	}
}

func (f *Functions) note(n *Note) {
	if n.At.IsZero() {
		n.At = time.Now()
	}
	f.mu.Lock()
	listeners := make([]func(*Note), 0, len(f.listeners))
	for _, fn := range f.listeners {
		listeners = append(listeners, fn)
	}
	if n.Kind == "agent_reply" {
		f.replies = append(f.replies, *n)
	}
	if len(listeners) == 0 && (n.Kind == "failed" || n.Kind == "unknown") {
		// Sami hears of it when a call starts again.
		f.missed = append(f.missed, *n)
		if len(f.missed) > 20 {
			f.missed = f.missed[len(f.missed)-20:]
		}
	}
	f.mu.Unlock()
	for _, fn := range listeners {
		fn(n)
	}
}

// Close sends the writes still queued, as Sami was told they would be, and
// stops watching for replies.
func (f *Functions) Close() {
	f.queue.Flush()
	f.stop()
}

func (f *Functions) queueDone(p *Pending) {
	fields := map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "summary": p.Summary}
	n := Note{Kind: "sent", Act: p.Act, Ask: p.AskID, Title: p.Title, Text: p.Summary}
	switch {
	case p.State == StateUnknown:
		fields["error"] = p.Err.Error()
		n.Kind, n.Text = "unknown", p.Summary+": Dispatch gave no clear answer (none came, or a server error), so it may or may not have been made"
		f.cfg.Audit.Write(p.Call, "unknown", fields)
	case p.Err != nil:
		fields["error"] = p.Err.Error()
		n.Kind, n.Text = "failed", p.Summary+": "+speakableError(p.Err)
		f.cfg.Audit.Write(p.Call, "failed", fields)
	default:
		f.cfg.Audit.Write(p.Call, "sent", fields)
	}
	f.note(&n)
}

// speakableError is what the voice can say of a write's failure.
func speakableError(err error) string {
	if errors.Is(err, errNotSent) {
		return strings.TrimPrefix(err.Error(), errNotSent.Error()+": ")
	}
	var h *HTTPError
	if errors.As(err, &h) {
		switch {
		case h.Code == "STALE_EDIT" || h.Code == "ASK_EDITED" || h.Code == "EDITED_AT_MISMATCH" || h.Status == 409 && strings.Contains(strings.ToLower(h.Code), "edit"):
			return "the ask changed since it was read, so Dispatch refused the answer"
		case h.Code == "REVIEW_VERSION_MOVED":
			return "a newer version was posted since, so Dispatch refused the review"
		case h.Status == 401 || h.Status == 403:
			return "Dispatch refused the token (" + strconv.Itoa(h.Status) + " " + h.Code + ")"
		}
		return "Dispatch refused it (" + strconv.Itoa(h.Status) + " " + h.Code + ")"
	}
	return "it did not reach Dispatch: " + err.Error()
}

func jsonOut(status tools.Status, v any) tools.Result {
	data, err := json.Marshal(v)
	if err != nil {
		return tools.Result{Status: tools.StatusError, Output: `{"error":"the result could not be encoded"}`}
	}
	return tools.Result{Status: status, Output: string(data)}
}

func refused(message string) tools.Result {
	return jsonOut(tools.StatusRefused, map[string]string{"error": message})
}

func failed(err error) tools.Result {
	status := tools.StatusError
	if errors.Is(err, context.Canceled) {
		status = tools.StatusCancelled
	}
	return jsonOut(status, map[string]string{"error": err.Error()})
}

func decode(call *tools.Call, into any) error {
	if len(call.Args) == 0 {
		return nil
	}
	return json.Unmarshal(call.Args, into)
}

// flexInt is an integer argument a model may send as a number or as text.
type flexInt int64

func (n *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	s = strings.TrimPrefix(s, "#")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("not a number: %s", s)
	}
	*n = flexInt(v)
	return nil
}

// mark is the line every write ends with: Sami's words as the voice heard
// them, so the asking agent knows these are his words.
func mark(heard string) string {
	heard = strings.TrimSpace(strings.ReplaceAll(heard, `"`, "'"))
	if heard == "" {
		return "(Sami, by voice)"
	}
	return `(Sami, by voice: "` + cut(heard, 400) + `")`
}

func withMark(text, heard string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return mark(heard)
	}
	return text + "\n\n" + mark(heard)
}

// refOf is the ref of ask id, made when first seen. f.mu is held.
func (f *Functions) refOfLocked(id string) string {
	if ref, ok := f.ids[id]; ok {
		return ref
	}
	ref := "a" + strconv.Itoa(len(f.ids)+1)
	f.ids[id], f.refs[ref] = ref, id
	return ref
}

// askID resolves an ask's ref (a2), or an id or id prefix as is.
func (f *Functions) askID(ref string) (string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	f.mu.Lock()
	id, ok := f.refs[ref]
	f.mu.Unlock()
	if ok {
		return id, nil
	}
	if len(ref) >= 8 && safeID(ref) {
		return ref, nil
	}
	return "", fmt.Errorf("no ask has ref %q; call inbox for the refs", ref)
}

var githubPullLink = regexp.MustCompile(`https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([0-9]+)`)

// PullRef is a pull request a text names.
type PullRef struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

func pullsIn(text string) []PullRef {
	var out []PullRef
	for _, m := range githubPullLink.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		ref := PullRef{Repo: m[1], Number: n}
		if !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return out
}

type askBrief struct {
	Ref      string    `json:"ref"`
	Kind     string    `json:"kind"`
	Issue    string    `json:"issue"`
	Project  string    `json:"project,omitempty"`
	AskedBy  string    `json:"asked_by,omitempty"`
	Urgency  string    `json:"urgency,omitempty"`
	Question string    `json:"question"`
	Options  []string  `json:"options,omitempty"`
	Pulls    []PullRef `json:"pull_requests,omitempty"`
	Replies  int       `json:"replies,omitempty"`
	// ChangedSinceRead marks an ask that changed since it was read to
	// Sami: a write on it is refused until read_ask reads it again.
	ChangedSinceRead bool `json:"changed_since_read,omitempty"`
}

func askedBy(a *Ask) string {
	if a.Author == nil {
		return ""
	}
	if a.Author.Origin != nil && a.Author.Origin.SessionTitle != "" {
		return a.Author.Origin.SessionTitle
	}
	if a.Author.Kind == "user" {
		return a.Author.ID
	}
	return "an agent"
}

// brief is ask a as the model reads it, and keeps a's snapshot: what Sami
// is told. full (read_ask) always takes the ask as it reads now. An Inbox
// read never replaces a snapshot the ask changed from: a write stays bound
// to what Sami heard, and is refused until read_ask reads the ask again.
func (f *Functions) brief(a *Ask, questionMax int, full bool) askBrief {
	f.mu.Lock()
	ref := f.refOfLocked(a.ID)
	snap := askSnap{EditedAt: a.EditedAt, Full: full}
	for _, o := range a.Options {
		snap.Labels = append(snap.Labels, o.Label)
	}
	old, had := f.snaps[a.ID]
	if a.Approval != nil {
		snap.RequestedVersion = a.Approval.RequestedVersion
		snap.Docs = slices.Clone(a.Approval.Docs())
	} else if had && sameEdit(old.EditedAt, a.EditedAt) {
		// An Inbox row with no approval: keep what read_ask read.
		snap.RequestedVersion, snap.Docs = old.RequestedVersion, old.Docs
	}
	changed := false
	switch {
	case full || !had:
		f.snaps[a.ID] = snap
	case changedSince(old, a) != "":
		changed = true
	default:
		snap.Full = old.Full
		f.snaps[a.ID] = snap
	}
	f.mu.Unlock()
	b := askBrief{Ref: ref, Kind: a.Kind, Issue: Plain(a.Title()), AskedBy: Plain(askedBy(a)), Urgency: a.Urgency, Question: cut(Plain(a.Question), questionMax), Pulls: pullsIn(a.Question), ChangedSinceRead: changed}
	if project, _, ok := strings.Cut(a.IssueKey, "-"); ok {
		b.Project = project
	}
	for _, o := range a.Options {
		b.Options = append(b.Options, Plain(o.Label))
	}
	if a.Thread != nil {
		b.Replies = len(a.Thread.Replies)
	}
	return b
}

func (f *Functions) inbox(ctx context.Context, _ *tools.Call) tools.Result {
	asks, err := f.cfg.Dispatch.Inbox(ctx)
	if err != nil {
		return failed(err)
	}
	out := struct {
		Count int        `json:"count"`
		Asks  []askBrief `json:"asks"`
	}{Count: len(asks), Asks: []askBrief{}}
	for i := range asks {
		out.Asks = append(out.Asks, f.brief(&asks[i], 600, false))
	}
	return jsonOut(tools.StatusOK, out)
}

type optionOut struct {
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type replyOut struct {
	From string `json:"from"`
	Said string `json:"said"`
	At   string `json:"at,omitempty"`
}

type approvalOut struct {
	Document         string `json:"document"`
	RequestedVersion int    `json:"requested_version"`
	ApprovedVersion  int    `json:"approved_version,omitempty"`
	Changes          string `json:"changes_since_approved,omitempty"`
	// Documents is every document the verdict is on, the first above too.
	Documents []docOut `json:"documents"`
}

type docOut struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
}

type askFull struct {
	askBrief
	Options        []optionOut  `json:"options,omitempty"`
	IssueKey       string       `json:"issue_key"`
	AskedBySession string       `json:"asked_by_session,omitempty"`
	Thread         []replyOut   `json:"thread,omitempty"`
	Approval       *approvalOut `json:"approval,omitempty"`
}

func (f *Functions) readAsk(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask string `json:"ask"`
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
	full := askFull{askBrief: f.brief(&a, 5000, true), IssueKey: a.IssueKey, AskedBySession: a.AuthorSession()}
	full.askBrief.Options = nil
	for i, o := range a.Options {
		full.Options = append(full.Options, optionOut{Number: i + 1, Label: Plain(o.Label), Description: cut(Plain(o.Description), 400)})
	}
	if a.Thread != nil {
		replies := a.Thread.Replies
		if len(replies) > 6 {
			replies = replies[len(replies)-6:]
		}
		for _, r := range replies {
			from := ""
			if r.Author != nil {
				from = r.Author.ID
				if r.Author.Origin != nil && r.Author.Origin.SessionTitle != "" {
					from = r.Author.Origin.SessionTitle
				}
			}
			full.Thread = append(full.Thread, replyOut{From: Plain(from), Said: cut(Plain(r.Body), 600), At: r.CreatedAt})
		}
	}
	if ap := a.Approval; ap != nil {
		out := &approvalOut{Document: Plain(ap.Name), RequestedVersion: ap.RequestedVersion}
		for _, doc := range ap.Docs() {
			out.Documents = append(out.Documents, docOut{Name: Plain(doc.Name), Version: doc.RequestedVersion})
		}
		if ap.Approved != nil {
			out.ApprovedVersion = ap.Approved.Version
		}
		if out.ApprovedVersion > 0 && out.ApprovedVersion != ap.RequestedVersion {
			before, errBefore := f.cfg.Dispatch.VersionText(ctx, ap.ArtifactID, out.ApprovedVersion)
			after, errAfter := f.cfg.Dispatch.VersionText(ctx, ap.ArtifactID, ap.RequestedVersion)
			if errBefore == nil && errAfter == nil {
				out.Changes = cut(Plain(lineDiff(before, after)), 6000)
			}
		}
		full.Approval = out
	}
	return jsonOut(tools.StatusOK, full)
}

// matchOptions maps Sami's choice to the ask's option labels: a number, an
// exact label, or the one label it begins (three letters or more). Words
// around a label do not match it: "do not ship it" is not "Ship it".
func matchOptions(options []Option, said string) ([]string, error) {
	said = strings.TrimSpace(said)
	if said == "" {
		return nil, nil
	}
	var labels []string
	for _, part := range strings.FieldsFunc(said, func(r rune) bool { return r == '|' || r == '\n' }) {
		p := strings.TrimPrefix(norm(part), "option ")
		if p == "" {
			continue
		}
		label, err := matchOption(options, p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	return labels, nil
}

var numberWords = map[string]int{"one": 1, "first": 1, "two": 2, "second": 2, "three": 3, "third": 3, "four": 4, "fourth": 4, "five": 5, "fifth": 5}

func matchOption(options []Option, p string) (string, error) {
	n, err := strconv.Atoi(p)
	if err != nil {
		n = numberWords[p]
	}
	if n >= 1 && n <= len(options) {
		return options[n-1].Label, nil
	}
	var partial []string
	for _, o := range options {
		l := norm(o.Label)
		if l == p {
			return o.Label, nil
		}
		if len(p) >= 3 && strings.HasPrefix(l, p) {
			partial = append(partial, o.Label)
		}
	}
	if len(partial) == 1 {
		return partial[0], nil
	}
	labels := make([]string, len(options))
	for i, o := range options {
		labels[i] = strconv.Itoa(i+1) + ". " + o.Label
	}
	if len(partial) > 1 {
		return "", fmt.Errorf("%q matches several options: %s. Ask Sami which one", p, strings.Join(partial, "; "))
	}
	return "", fmt.Errorf("%q matches no option. The options are: %s", p, strings.Join(labels, "; "))
}

func (f *Functions) queued(p *Pending, extra map[string]any) tools.Result {
	out := map[string]any{"queued": true, "act": p.Act, "ask": p.Title, "sends_seconds_after_you_speak": int(f.queue.Wait().Seconds()), "what": p.Summary,
		"say": "Say in one short sentence what you queued on which ask, and that it leaves a few seconds after you finish unless Sami says undo. It is not sent yet: do not say it was sent."}
	for k, v := range extra {
		out[k] = v
	}
	f.cfg.Audit.Write(p.Call, "queued", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "summary": p.Summary})
	return jsonOut(tools.StatusOK, out)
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
	// The answer is bound to the ask as it reads now: its id, its options and
	// its last edit, whatever Sami says or the Inbox does next.
	snap, ok := f.snapshot(id)
	if !ok {
		return refused("Read the ask to Sami first (inbox or read_ask): an answer is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if a.Kind == "approval" {
		return refused("This ask is an approval: use review.")
	}
	if why := changedSince(snap, &a); why != "" {
		return refused(why)
	}
	labels, err := matchOptions(a.Options, args.Option)
	if err != nil {
		return refused(err.Error())
	}
	text := strings.TrimSpace(args.Text)
	if len(labels) == 0 && text == "" {
		return refused("Say which option Sami chose, or his words for the answer.")
	}
	if err := ctx.Err(); err != nil {
		return failed(err) // cancelled before it was queued: nothing is
	}
	summary := "answer " + strings.Join(labels, " and ")
	if len(labels) == 0 {
		summary = "answer in his words"
	}
	if text != "" && len(labels) > 0 {
		summary += ", with his words"
	}
	body := withMark(text, call.Heard)
	// Dispatch refuses the answer if the ask is edited before it leaves.
	editedAt := snap.EditedAt
	d := f.cfg.Dispatch
	p := f.queue.Add("answer_ask", a.ID, Plain(a.Title()), summary, call.ID, func(ctx context.Context) error {
		return d.Answer(ctx, a.ID, labels, body, editedAt)
	})
	return f.queued(&p, map[string]any{"options": labels})
}

func (f *Functions) review(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask      string `json:"ask"`
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask and decision are required")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	state := ""
	switch d := norm(args.Decision); {
	case strings.HasPrefix(d, "approve"):
		state = "approved"
	case strings.Contains(d, "change") || strings.HasPrefix(d, "reject"):
		state = "changes_requested"
	default:
		return refused("decision is approve or request_changes")
	}
	reason := strings.TrimSpace(args.Reason)
	if state == "changes_requested" && reason == "" {
		return refused("Ask Sami what he wants changed: request_changes needs his reason.")
	}
	snap, ok := f.snapshot(id)
	if !ok || !snap.Full || snap.RequestedVersion <= 0 {
		return refused("Call read_ask first and tell Sami each document and version he approves and what changed: a review is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if a.Kind != "approval" || a.Approval == nil || a.Approval.ArtifactID == "" || a.Approval.RequestedVersion <= 0 {
		return refused("This ask is not an approval: use answer_ask.")
	}
	if why := changedSince(snap, &a); why != "" {
		return refused(why)
	}
	if reason == "" {
		reason = "Approved by voice."
	}
	body := withMark(reason, call.Heard)
	// Dispatch sets the verdict on every document of the open approval ask
	// for the artifact, and refuses it if the version moved (409
	// REVIEW_VERSION_MOVED).
	artifact, version := a.Approval.ArtifactID, snap.RequestedVersion
	var docs []string
	for _, doc := range snap.Docs {
		docs = append(docs, Plain(doc.Name)+" version "+strconv.Itoa(doc.RequestedVersion))
	}
	if len(docs) == 0 {
		docs = []string{Plain(a.Approval.Name) + " version " + strconv.Itoa(version)}
	}
	summary := "approve " + strings.Join(docs, " and ")
	if state == "changes_requested" {
		summary = "request changes to " + strings.Join(docs, " and ")
	}
	if err := ctx.Err(); err != nil {
		return failed(err) // cancelled before it was queued: nothing is
	}
	d := f.cfg.Dispatch
	p := f.queue.Add("review", a.ID, Plain(a.Title()), summary, call.ID, func(ctx context.Context) error {
		// The review route names no ask: read the ask again just before it
		// leaves, and send nothing if it closed or changed.
		now, err := d.ReadAsk(ctx, a.ID)
		if err != nil {
			return fmt.Errorf("%w: read the ask before the review: %w", errNotSent, err)
		}
		if why := stillOpen(snap, &now); why != "" {
			return fmt.Errorf("%w: %s, so the review did not leave", errNotSent, why)
		}
		return d.Review(ctx, artifact, version, state, body)
	})
	return f.queued(&p, map[string]any{"version": version, "documents": docs})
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
	snap, ok := f.snapshot(id)
	if !ok {
		return refused("Read the ask to Sami first (inbox or read_ask): a decline is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if why := changedSince(snap, &a); why != "" {
		return refused(why)
	}
	note := withMark(args.Note, call.Heard)
	if err := ctx.Err(); err != nil {
		return failed(err) // cancelled before it was queued: nothing is
	}
	d := f.cfg.Dispatch
	p := f.queue.Add("decline_ask", a.ID, Plain(a.Title()), "decline", call.ID, func(ctx context.Context) error {
		// The decline route takes no edit guard: read the ask again just
		// before it leaves, and send nothing if it closed or changed.
		now, err := d.ReadAsk(ctx, a.ID)
		if err != nil {
			return fmt.Errorf("%w: read the ask before declining: %w", errNotSent, err)
		}
		if why := stillOpen(snap, &now); why != "" {
			return fmt.Errorf("%w: %s, so the decline did not leave", errNotSent, why)
		}
		return d.Decline(ctx, a.ID, note)
	})
	return f.queued(&p, nil)
}

func (f *Functions) comment(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Issue string `json:"issue"`
		Body  string `json:"body"`
	}
	if err := decode(call, &args); err != nil || strings.TrimSpace(args.Issue) == "" || strings.TrimSpace(args.Body) == "" {
		return refused("issue and body are required")
	}
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	body := withMark(args.Body, call.Heard)
	id, err := f.cfg.Dispatch.Comment(ctx, args.Issue, body)
	if err != nil {
		f.cfg.Audit.Write(call.ID, "failed", map[string]any{"kind": "comment", "issue": args.Issue, "error": err.Error()})
		return failed(errors.New(speakableError(err)))
	}
	f.mu.Lock()
	f.nComments++
	a := &act{ID: "c" + strconv.Itoa(f.nComments), Kind: "comment", Target: strings.ToUpper(args.Issue), Text: body, CommentID: id, At: time.Now()}
	f.acts = append(f.acts, a)
	f.mu.Unlock()
	f.cfg.Audit.Write(call.ID, "written", map[string]any{"act": a.ID, "kind": "comment", "issue": a.Target, "comment": id, "text": body})
	return jsonOut(tools.StatusOK, map[string]any{"posted": true, "act": a.ID, "issue": a.Target})
}

func (f *Functions) askAgent(ctx context.Context, call *tools.Call) tools.Result {
	return f.message(ctx, call, "btw")
}

func (f *Functions) tellAgent(ctx context.Context, call *tools.Call) tools.Result {
	return f.message(ctx, call, "steer")
}

func (f *Functions) message(ctx context.Context, call *tools.Call, delivery string) tools.Result {
	var args struct {
		Target string `json:"target"`
		Text   string `json:"text"`
	}
	if err := decode(call, &args); err != nil || strings.TrimSpace(args.Target) == "" || strings.TrimSpace(args.Text) == "" {
		return refused("target and text are required")
	}
	session := strings.TrimSpace(args.Target)
	if !safeID(session) || len(session) < 20 {
		return refused("target is a session id, from read_ask's asked_by_session")
	}
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	body := withMark(args.Text, call.Heard)
	sent, err := f.cfg.Dispatch.SendToAgent(ctx, session, body, delivery, "")
	if err != nil {
		f.cfg.Audit.Write(call.ID, "failed", map[string]any{"kind": call.Name, "session": session, "error": err.Error()})
		return failed(errors.New(speakableError(err)))
	}
	f.mu.Lock()
	f.nMessages++
	a := &act{ID: "m" + strconv.Itoa(f.nMessages), Kind: "message", Target: session, Text: body, MessageID: sent.ID, Session: session, At: time.Now()}
	f.acts = append(f.acts, a)
	f.mu.Unlock()
	f.cfg.Audit.Write(call.ID, "message_sent", map[string]any{"act": a.ID, "kind": call.Name, "session": session, "message": sent.ID, "delivery": delivery,
		"delivery_state": sent.State, "delivery_error": sent.Error, "text": body})
	// What the relay settled within a second is all that is known of the
	// delivery: say no more than it.
	switch sent.State {
	case "failed":
		return jsonOut(tools.StatusError, map[string]any{"sent": false, "act": a.ID,
			"error": "Dispatch keeps the message, but it could not reach the session: " + cut(Plain(sent.Error), 200)})
	case "queued":
		go f.watchReplies(sent.ID, session)
		return jsonOut(tools.StatusOK, map[string]any{"sent": true, "act": a.ID, "delivery": "the session is not running now: it gets the message when it runs again", "reply": "comes later as a note"})
	case "sent", "accepted":
		go f.watchReplies(sent.ID, session)
		return jsonOut(tools.StatusOK, map[string]any{"sent": true, "act": a.ID, "delivery": "delivered to the session", "reply": "comes later as a note"})
	}
	go f.watchReplies(sent.ID, session)
	return jsonOut(tools.StatusOK, map[string]any{"sent": true, "act": a.ID, "delivery": "Dispatch took it; its delivery is not settled yet", "reply": "comes later as a note"})
}

// watchReplies notes each reply the session writes in message id's
// conversation, for ReplyWatch.
func (f *Functions) watchReplies(id, session string) {
	ticker := time.NewTicker(f.cfg.ReplyPoll)
	defer ticker.Stop()
	end := time.After(f.cfg.ReplyWatch)
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-end:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
		replies, err := f.cfg.Dispatch.Replies(ctx, id)
		cancel()
		if err != nil {
			continue
		}
		for _, r := range replies {
			f.mu.Lock()
			seen := f.seen[r.ID]
			f.seen[r.ID] = true
			f.mu.Unlock()
			if seen {
				continue
			}
			title := session
			if r.Author != nil && r.Author.Origin != nil && r.Author.Origin.SessionTitle != "" {
				title = r.Author.Origin.SessionTitle
			}
			f.cfg.Audit.Write("", "agent_reply", map[string]any{"message": id, "reply": r.ID, "session": session, "text": r.Body})
			f.note(&Note{Kind: "agent_reply", Title: Plain(title), Text: cut(Plain(r.Body), 1500), Session: session})
		}
	}
}

func (f *Functions) agentReplies(context.Context, *tools.Call) tools.Result {
	f.mu.Lock()
	replies := slices.Clone(f.replies)
	f.mu.Unlock()
	if replies == nil {
		replies = []Note{}
	}
	return jsonOut(tools.StatusOK, map[string]any{"replies": replies})
}

func (f *Functions) undo(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Act string `json:"act"`
	}
	_ = decode(call, &args)
	target := strings.ToLower(strings.TrimSpace(args.Act))
	if target == "" {
		target = f.lastAct()
		if target == "" {
			return refused("Nothing written from this voice can be taken back.")
		}
	}
	if f.queue.Holds(target) {
		p, err := f.queue.Undo(target)
		if err != nil {
			return refused(err.Error())
		}
		f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title})
		return jsonOut(tools.StatusOK, map[string]any{"undone": true, "act": p.Act, "ask": p.Title, "sent": false, "what": p.Summary})
	}
	// The act is claimed under the lock before its undo goes out, so two
	// undos of it send one.
	f.mu.Lock()
	var a *act
	for _, x := range f.acts {
		if x.ID == target {
			a = x
		}
	}
	undone, busy := a != nil && a.Undone, a != nil && a.undoing
	if a != nil && !undone && !busy {
		a.undoing = true
	}
	f.mu.Unlock()
	switch {
	case a == nil:
		return refused("No write has act " + target + ".")
	case undone:
		return refused(target + " was already taken back.")
	case busy:
		return refused(target + " is being taken back now.")
	}
	var err error
	switch a.Kind {
	case "comment":
		err = f.cfg.Dispatch.DeleteComment(ctx, a.CommentID)
	case "message":
		// Dispatch deletes only issue messages; a direct message is taken
		// back with a reply in its conversation.
		var sent MessageSent
		sent, err = f.cfg.Dispatch.SendToAgent(ctx, a.Session, "Please ignore my last message: I took it back. "+mark(call.Heard), "aside", a.MessageID)
		if err == nil && sent.State == "failed" {
			err = fmt.Errorf("%w: the withdrawal could not reach the session: %s", errNotSent, cut(Plain(sent.Error), 200))
		}
	}
	f.mu.Lock()
	a.undoing = false
	if err == nil {
		a.Undone = true
	}
	f.mu.Unlock()
	if err != nil {
		f.cfg.Audit.Write(call.ID, "failed", map[string]any{"kind": "undo", "act": a.ID, "error": err.Error()})
		return failed(errors.New(speakableError(err)))
	}
	f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": a.ID, "kind": a.Kind, "target": a.Target})
	return jsonOut(tools.StatusOK, map[string]any{"undone": true, "act": a.ID})
}

// lastAct is the newest write that undo could take back, by when it was
// made: a queued write still queued, or a comment or message not undone.
func (f *Functions) lastAct() string {
	items := f.queue.Items()
	newest, at := "", time.Time{}
	for i := range items {
		if p := &items[i]; p.State == StateQueued && !p.At.Before(at) {
			newest, at = p.Act, p.At
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.acts {
		if !a.Undone && !a.undoing && !a.At.Before(at) {
			newest, at = a.ID, a.At
		}
	}
	return newest
}

func (f *Functions) githubPull(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Repo   string  `json:"repo"`
		Number flexInt `json:"number"`
	}
	if err := decode(call, &args); err != nil {
		return refused("repo and number are required")
	}
	s, err := f.cfg.GitHub.Pull(ctx, strings.TrimSpace(args.Repo), int(args.Number))
	if err != nil {
		return failed(err)
	}
	return jsonOut(tools.StatusOK, s)
}

func (f *Functions) githubFile(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Repo, Path, Ref string
	}
	if err := decode(call, &args); err != nil {
		return refused("repo and path are required")
	}
	text, err := f.cfg.GitHub.File(ctx, strings.TrimSpace(args.Repo), args.Path, args.Ref, 6000)
	if err != nil {
		return failed(err)
	}
	return jsonOut(tools.StatusOK, map[string]string{"text": text})
}

func (f *Functions) githubJobLog(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Repo string  `json:"repo"`
		Job  flexInt `json:"job"`
	}
	if err := decode(call, &args); err != nil {
		return refused("repo and job are required")
	}
	text, err := f.cfg.GitHub.JobLog(ctx, strings.TrimSpace(args.Repo), int64(args.Job), 4000)
	if err != nil {
		return failed(err)
	}
	return jsonOut(tools.StatusOK, map[string]string{"log_end": text})
}

// lineDiff lists the lines added (+) and removed (-) from before to after,
// by their longest common subsequence; a pair too large to compare gives
// the new version's headings.
func lineDiff(before, after string) string {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	if len(a)*len(b) > 4_000_000 {
		var heads []string
		for _, l := range b {
			if strings.HasPrefix(strings.TrimSpace(l), "#") {
				heads = append(heads, l)
			}
		}
		return fmt.Sprintf("Too many changes to list: %d lines then, %d now. The new version's headings:\n%s", len(a), len(b), strings.Join(heads, "\n"))
	}
	n, m := len(a), len(b)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			if strings.TrimSpace(a[i]) != "" {
				out = append(out, "- "+a[i])
			}
			i++
		default:
			if strings.TrimSpace(b[j]) != "" {
				out = append(out, "+ "+b[j])
			}
			j++
		}
	}
	for ; i < n; i++ {
		if strings.TrimSpace(a[i]) != "" {
			out = append(out, "- "+a[i])
		}
	}
	for ; j < m; j++ {
		if strings.TrimSpace(b[j]) != "" {
			out = append(out, "+ "+b[j])
		}
	}
	return strings.Join(out, "\n")
}
