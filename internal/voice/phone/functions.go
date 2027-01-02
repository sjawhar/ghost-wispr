package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Note is something the page shows, and, for an agent's reply, the voice
// says: a write made or not made, or a reply.
type Note struct {
	Kind    string    `json:"kind"` // sent, failed, unknown or agent_reply; "" is not shown
	Title   string    `json:"title,omitempty"`
	Text    string    `json:"text"`
	Session string    `json:"session,omitempty"`
	At      time.Time `json:"at"`
	// Waits says, of a message sent, why its agent does not have it yet.
	Waits string `json:"waits,omitempty"`
	// Say, when set, is what the voice is asked to tell Sami, and tries how
	// often it was asked, the last time after speech after. about is what it
	// is on, and heard what Sami heard of the voice since it was first
	// asked: once that speaks of it, the note is told.
	Say          string `json:"-"`
	tries        int
	after        uint64
	about, heard string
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
	// ReplyPoll is how often an agent's reply is looked for, ReplyWatch for
	// how long after the message; 0 is 5 s and 2 hours.
	ReplyPoll, ReplyWatch time.Duration
	Logf                  func(string, ...any)
}

// handler is one phone function.
type handler struct {
	function tools.Function
	run      func(context.Context, *tools.Call) tools.Result
}

// askSnap is a revision of an ask as the voice read it, at a time. An answer
// carries EditedAt, so Dispatch refuses it if the ask changed since.
type askSnap struct {
	EditedAt *string
	at       time.Time
}

// Functions is what the phone voice can call: the function set's Dispatch
// reads and the phone's own functions, declared to the engine as one list.
// It acts as Sami, with Sami's own Dispatch token, and makes each write in
// the call that asks for it: the call's result is what Dispatch did.
type Functions struct {
	cfg      FunctionsConfig
	handlers map[string]handler
	logf     func(string, ...any)
	ctx      context.Context
	stop     context.CancelFunc
	// work counts the calls running (Go): Close waits for them.
	work sync.WaitGroup

	mu      sync.Mutex
	refs    map[string]string      // ask ref (a1) to ask id
	ids     map[string]string      // ask id to ref
	snaps   map[string][]askSnap   // by ask id, oldest first
	reads   map[*tools.Call][]*Ask // the asks a read found, until the voice has its result
	titles  map[string]string      // agents' titles, by session
	written []*written             // every write asked for, in the order asked
	orders  int                    // how many were
	talk    []string               // the calls (tools.Call.SessionID) of this conversation
	routes  []route                // Dispatch's routes, once read (dispatchRoutes)
	replies []Note
	seen    map[string]bool  // reply ids already noted
	listen  func(*Note) bool // the live call's
	untold  []*Note          // the notes that came while no call was on
	calls   int              // the calls that listened so far
}

// NewFunctions returns the phone's functions.
func NewFunctions(cfg *FunctionsConfig) *Functions {
	f := &Functions{cfg: *cfg, handlers: map[string]handler{}, refs: map[string]string{}, ids: map[string]string{},
		snaps: map[string][]askSnap{}, reads: map[*tools.Call][]*Ask{}, titles: map[string]string{}, seen: map[string]bool{}, logf: cfg.Logf}
	if f.logf == nil {
		f.logf = logf
	}
	if f.cfg.ReplyPoll == 0 {
		f.cfg.ReplyPoll = 5 * time.Second
	}
	if f.cfg.ReplyWatch == 0 {
		f.cfg.ReplyWatch = 2 * time.Hour
	}
	f.ctx, f.stop = context.WithCancel(context.Background())
	f.register()
	return f
}

// Go runs fn, a call's work, on its own goroutine. Close waits for it.
func (f *Functions) Go(fn func()) { f.work.Go(fn) }

// Close waits for the calls running, then stops the watches on replies. No
// call may start once it began.
func (f *Functions) Close() {
	f.work.Wait()
	f.stop()
}

// schema is a JSON schema of an object of string properties, the named
// ones required. Only keywords a Gemini think entry carries are used
// (dgagent.GeminiKeywords): no arrays, no enums.
func schema(properties, required string) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{` + properties + `},"required":[` + required + `],"additionalProperties":false}`)
}

func (f *Functions) register() {
	add := func(name, description string, params json.RawMessage, writes bool, run func(context.Context, *tools.Call) tools.Result) {
		f.handlers[name] = handler{function: tools.Function{Name: name, Description: description, Parameters: params, Writes: writes}, run: run}
	}
	const ask = `"ask":{"type":"string","description":"The ask's ref from inbox, such as a2, or its id"}`
	if f.cfg.Dispatch != nil {
		add("inbox", "List the asks that wait on Sami in the Dispatch Inbox, most urgent first. Each has a ref (a1, a2, …) for the other functions.",
			schema(``, ``), false, f.inbox)
		add("read_ask", "Read one ask in full: its question, its options with what each does, who asks, its thread, the pull requests it names, and for an approval each document with what changed in it.",
			schema(ask, `"ask"`), false, f.readAsk)
		add("answer_ask", "Answer an ask as Sami, at once: a question with the option they chose, their own words, or both; an approval with the option \"approve\" or \"request changes\" and, as text, what they want changed. Calling it again replaces the answer.",
			schema(ask+`,"option":{"type":"string","description":"The option's number or label; separate several with |"},"text":{"type":"string","description":"The answer in words, or the reason"}`, `"ask"`), true, f.answerAsk)
		add("decline_ask", "Decline a question ask as Sami, at once: it closes with no answer, and the asking agent decides alone.",
			schema(ask+`,"note":{"type":"string"}`, `"ask"`), true, f.declineAsk)
		add("comment", "Write a comment as Sami, at once: on an issue (issue), as a reply under an ask without answering it (ask), or as a reply to a comment (issue and reply_to).",
			schema(`"issue":{"type":"string","description":"An issue key, such as INFRA-12"},"ask":{"type":"string","description":"An ask's ref or id"},"reply_to":{"type":"string","description":"A comment's id"},"body":{"type":"string"}`, `"body"`), true, f.comment)
		add("agents", "Find the agent sessions that run now, by words of their titles, such as a name, a project or an issue key. Names heard on a call can be misspelled: with no match it lists the named agents, so that you can pick the one that sounds right.",
			schema(`"query":{"type":"string"}`, `"query"`), false, f.agents)
		add("ask_agent", "Ask an agent a question as Sami, at once, beside its work. Its reply comes to you later as a program note.",
			schema(`"agent":{"type":"string","description":"A session id, or the agent's name"},"text":{"type":"string"}`, `"agent","text"`), true, f.askAgent)
		add("tell_agent", "Give an agent an instruction as Sami, at once: it changes what the agent does now. Its reply comes to you later as a program note.",
			schema(`"agent":{"type":"string","description":"A session id, or the agent's name"},"text":{"type":"string"}`, `"agent","text"`), true, f.tellAgent)
		add("agent_replies", "Read the replies agents sent to the messages from this voice.", schema(``, ``), false, f.agentReplies)
		add("create_issue", "Create a Dispatch issue as Sami, at once.",
			schema(`"project":{"type":"string","description":"The project key, such as INFRA"},"title":{"type":"string"},"body":{"type":"string","description":"The issue's text, in markdown"},"parent":{"type":"string","description":"The key of its parent issue"}`, `"project","title","body"`), true, f.createIssue)
		add("undo", "Take back the last write, or the one act names, if it is a comment or a message. A comment is deleted; an agent is told to ignore the message. To change an answer, call answer_ask again.",
			schema(`"act":{"type":"string","description":"The act in the write's result, such as w2; empty for the last write"}`, ``), true, f.undo)
		add("sent", "Read every write of this call, and of the call it resumed, in order, and how each ended. Use it when Sami asks what was sent, answered or changed: you may no longer remember the start of a long call.", schema(``, ``), false, f.sent)
		add("dispatch_routes", "Find the Dispatch API routes that do something no other function does. Two you need not look up: PATCH /api/v2/issues/{key} changes an issue's status, priority or assignee, with "+phoneActor+" in the body, and GET /api/v2/comments?agent={session_id}&reply_to=none&include=replies&sort=-last_activity_at reads an agent's conversations.",
			schema(`"query":{"type":"string","description":"Words of what you want to do"}`, `"query"`), false, f.dispatchRoutes)
		add("dispatch_api", "Call one Dispatch API route as Sami, at once. Find the route and its fields with dispatch_routes first. A list answers a page of items and their total: read on at the address in next, or with offset where there is no next.",
			schema(`"method":{"type":"string","description":"GET, POST, PUT, PATCH or DELETE"},"path":{"type":"string","description":"The path with its query, beginning with /api/v2/"},"body":{"type":"string","description":"The JSON body, if the route takes one"}`, `"method","path"`), true, f.dispatchAPI)
	}
	if f.cfg.GitHub != nil {
		add("github_pull", "Read a GitHub pull request: title, state, body, each reviewer's latest verdict and words, and its checks with the failing ones. repo is owner/name.", schema(`"repo":{"type":"string"},"number":{"type":"integer","minimum":1}`, `"repo","number"`), false, f.githubPull)
		add("github_file", "Read a file of a GitHub repository at ref (a branch, tag or commit; empty for the default branch).", schema(`"repo":{"type":"string"},"path":{"type":"string"},"ref":{"type":"string"}`, `"repo","path"`), false, f.githubFile)
		add("github_job_log", "Read the end of a CI job's log. job is failing[].job of github_pull.", schema(`"repo":{"type":"string"},"job":{"type":"integer","minimum":1}`, `"repo","job"`), false, f.githubJobLog)
	}
}

// Only leaves the voice the functions named, and returns the names there is
// no function for. It comes before the first call.
func (f *Functions) Only(names []string) (missing []string) {
	for name := range f.handlers {
		if !slices.Contains(names, name) {
			delete(f.handlers, name)
		}
	}
	for _, name := range names {
		if _, mine := f.handlers[name]; !mine {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 || f.cfg.Set == nil {
		f.cfg.Set = nil
		return missing
	}
	return f.cfg.Set.Only(missing)
}

// Functions declares the set's functions and the phone's, ordered by name.
func (f *Functions) Functions() []tools.Function {
	var out []tools.Function
	if f.cfg.Set != nil {
		for _, fn := range f.cfg.Set.Functions() {
			if _, mine := f.handlers[fn.Name]; !mine {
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

// Writes reports whether call writes or sends.
func (f *Functions) Writes(call *tools.Call) bool {
	var args struct {
		Method string `json:"method"`
	}
	if call.Name == "dispatch_api" && decode(call, &args) == nil && strings.EqualFold(strings.TrimSpace(args.Method), http.MethodGet) {
		return false
	}
	return f.handlers[call.Name].function.Writes
}

// order gives write call its place among the writes, before any of it runs:
// undo goes by the order they were asked for in, and not by which began or
// ended first. Run does it for a call that has none.
func (f *Functions) order(call *tools.Call) *written {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.written {
		if w.call == call {
			return w
		}
	}
	f.orders++
	w := &written{ID: "w" + strconv.Itoa(f.orders), Kind: call.Name, Text: cut(string(call.Args), 200), call: call}
	f.written = append(f.written, w)
	return w
}

// settle ends write call's record when the function returned with no write.
func (f *Functions) settle(call *tools.Call) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.written {
		if w.call == call && w.state == "" {
			w.state = writeFailed
		}
	}
}

// Run runs one call and audits it with its result.
func (f *Functions) Run(ctx context.Context, call *tools.Call) tools.Result {
	if f.Writes(call) {
		f.order(call)
		defer f.settle(call)
	}
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	var r tools.Result
	switch h, ok := f.handlers[call.Name]; {
	case ok:
		r = h.run(ctx, call)
	case f.cfg.Set != nil:
		r = f.cfg.Set.Run(ctx, *call)
	default:
		r = jsonOut(tools.StatusError, map[string]string{"error": "no function " + call.Name})
	}
	f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": cut(r.Output, 4000)})
	return r
}

// Listen gives each note to fn, the live call's, from now on, and first the
// ones that came while no call was on. fn reports whether it took the note:
// an ended call takes none. remove ends it.
func (f *Functions) Listen(fn func(*Note) bool) (remove func()) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.listen = fn
	untold := f.untold
	f.untold = nil
	f.mu.Unlock()
	for _, n := range untold {
		f.deliver(n)
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.calls == call {
			f.listen = nil
		}
	}
}

// note keeps n if it is an agent's reply, and gives it to the live call.
func (f *Functions) note(n *Note) {
	n.At = time.Now()
	if n.Kind == "agent_reply" {
		f.mu.Lock()
		f.replies = append(f.replies, *n)
		f.mu.Unlock()
	}
	f.deliver(n)
}

// deliver gives n to the live call. With no call on, it waits for the next.
func (f *Functions) deliver(n *Note) {
	for {
		f.mu.Lock()
		fn := f.listen
		if fn == nil {
			f.untold = append(f.untold, n)
		}
		f.mu.Unlock()
		if fn == nil || fn(n) {
			return
		}
	}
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

// ref is ask id's ref, made when first seen.
func (f *Functions) ref(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ref, ok := f.ids[id]; ok {
		return ref
	}
	ref := "a" + strconv.Itoa(len(f.ids)+1)
	f.ids[id], f.refs[ref] = ref, id
	return ref
}

// askID resolves an ask's ref (a2), or takes an id as it is.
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
	IssueKey string    `json:"issue_key"`
	Issue    string    `json:"issue"`
	AskedBy  string    `json:"asked_by,omitempty"`
	Session  string    `json:"asked_by_session,omitempty"`
	Urgency  string    `json:"urgency,omitempty"`
	Question string    `json:"question"`
	Options  []string  `json:"options,omitempty"`
	Pulls    []PullRef `json:"pull_requests,omitempty"`
	Replies  int       `json:"replies,omitempty"`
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

// toldRevision is the revision of ask id that the voice had read when it
// made a call at the time at. A read that ends later, such as one the voice
// asked for beside the call, does not count.
func (f *Functions) toldRevision(id string, at time.Time) (editedAt *string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range slices.Backward(f.snaps[id]) {
		if s.at.Before(at) {
			return s.EditedAt, true
		}
	}
	return nil, false
}

// revision is the edited_at that an act on ask a is bound to: that of the ask
// as the voice had read it when it made call, else as it was read now.
func (f *Functions) revision(a *Ask, call *tools.Call) *string {
	if told, ok := f.toldRevision(a.ID, call.At); ok {
		return told
	}
	return a.EditedAt
}

// saw keeps the asks that read call found, for Given.
func (f *Functions) saw(call *tools.Call, asks ...*Ask) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[call] = asks
}

// Given says whether the voice was given call's result, and when. Only then
// does it know the asks as the call read them (toldRevision).
func (f *Functions) Given(call *tools.Call, given bool, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if given {
		for _, a := range f.reads[call] {
			f.snaps[a.ID] = append(f.snaps[a.ID], askSnap{a.EditedAt, at})
		}
	}
	delete(f.reads, call)
}

// brief is ask a as the model reads it, its question cut to questionMax.
func (f *Functions) brief(a *Ask, questionMax int) askBrief {
	b := askBrief{Ref: f.ref(a.ID), Kind: a.Kind, IssueKey: a.IssueKey, Issue: Plain(a.Title()), AskedBy: Plain(askedBy(a)), Session: a.AuthorSession(),
		Urgency: a.Urgency, Question: cut(Plain(a.Question), questionMax), Pulls: pullsIn(a.Question)}
	for _, o := range a.Options {
		b.Options = append(b.Options, Plain(o.Label))
	}
	if a.Thread != nil {
		b.Replies = len(a.Thread.Replies)
	}
	if b.Session != "" {
		f.mu.Lock()
		f.titles[b.Session] = b.AskedBy
		f.mu.Unlock()
	}
	return b
}

func (f *Functions) inbox(ctx context.Context, call *tools.Call) tools.Result {
	asks, err := f.cfg.Dispatch.Inbox(ctx)
	if err != nil {
		return failed(err)
	}
	out := struct {
		Count int        `json:"count"`
		Asks  []askBrief `json:"asks"`
	}{Count: len(asks), Asks: []askBrief{}}
	var seen []*Ask
	for i := range asks {
		out.Asks = append(out.Asks, f.brief(&asks[i], 600))
		seen = append(seen, &asks[i])
	}
	f.saw(call, seen...)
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

// docOut is one document of an approval as read_ask tells it.
type docOut struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	// ComparedWith is the version Changes tells the document against: the
	// one Sami approved, for the primary document when Dispatch gives it,
	// else the one before.
	ComparedWith int    `json:"compared_with,omitempty"`
	Changes      string `json:"changes,omitempty"`
	// FirstVersion marks a document with no version before it.
	FirstVersion bool `json:"first_version,omitempty"`
	// Unavailable says why what changed in it cannot be told.
	Unavailable string `json:"changes_unavailable,omitempty"`
}

// docChanges is document doc of an approval as read_ask tells it: its
// version, and what changed in it since approved (the version Sami
// approved; 0 when Dispatch does not give it) or else since the version
// before, or why that cannot be told.
func (f *Functions) docChanges(ctx context.Context, doc *ApprovalDoc, approved int) docOut {
	out := docOut{Name: Plain(doc.Name), Version: doc.RequestedVersion}
	since := doc.RequestedVersion - 1
	if approved > 0 {
		since = approved
	}
	switch {
	case doc.RequestedVersion <= 0:
		out.Unavailable = "Dispatch gives no version of it"
		return out
	case since == doc.RequestedVersion:
		out.ComparedWith, out.Changes = since, "none: it is the version Sami approved"
		return out
	case since <= 0:
		out.FirstVersion = true
		return out
	}
	before, err := f.cfg.Dispatch.VersionText(ctx, doc.ArtifactID, since)
	if err != nil {
		out.Unavailable = "its version " + strconv.Itoa(since) + " could not be read"
		return out
	}
	after, err := f.cfg.Dispatch.VersionText(ctx, doc.ArtifactID, doc.RequestedVersion)
	if err != nil {
		out.Unavailable = "its version " + strconv.Itoa(doc.RequestedVersion) + " could not be read"
		return out
	}
	// The texts as they are: Plain would hide a change in code or a link.
	out.ComparedWith = since
	out.Changes = cut(lineDiff(before, after), 3000)
	if strings.TrimSpace(out.Changes) == "" {
		out.Changes = "no line changed"
	}
	return out
}

type askFull struct {
	askBrief
	State     string      `json:"state,omitempty"`
	Options   []optionOut `json:"options,omitempty"`
	Thread    []replyOut  `json:"thread,omitempty"`
	Documents []docOut    `json:"documents,omitempty"`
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
	full := askFull{askBrief: f.brief(&a, 5000), State: a.State}
	for i, o := range a.Options {
		full.Options = append(full.Options, optionOut{Number: i + 1, Label: Plain(o.Label), Description: cut(Plain(o.Description), 400)})
	}
	if a.Thread != nil {
		replies := a.Thread.Replies
		for _, r := range replies[max(0, len(replies)-6):] {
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
		for _, doc := range ap.Docs() {
			approved := 0
			if doc.ArtifactID == ap.ArtifactID && ap.Approved != nil {
				approved = ap.Approved.Version
			}
			full.Documents = append(full.Documents, f.docChanges(ctx, &doc, approved))
		}
	}
	f.saw(call, &a)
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
