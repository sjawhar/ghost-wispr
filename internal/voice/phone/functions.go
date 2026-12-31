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

// Note is something the functions learned outside a call: a write sent or
// failed, a proposal dropped unheard in at-once mode, a write undone or a
// proposal Sami heard dropped, or an agent's reply. The call shows it on the
// page, says the outcome line of a write's note (outcomeLine) and tells the
// engine. A write's outcome note (sent, failed, unknown, undone) has an ID,
// and is kept, also across a restart (FunctionsConfig.NotesPath), until the
// live page acknowledges it (Ack) and its line was heard to its end (Heard).
type Note struct {
	ID    string `json:"id,omitempty"`
	Kind  string `json:"kind"` // sent, failed, unknown, undone, agent_reply
	Act   string `json:"act,omitempty"`
	Ask   string `json:"ask,omitempty"` // the ask id of a write on an ask
	Title string `json:"title,omitempty"`
	Text  string `json:"text"`
	// Write is the kind of the write the note is of (the function that
	// proposed it, kindDelete or kindWithdraw), and Verdict a review's
	// (verdictApprove or verdictChanges).
	Write   string `json:"write,omitempty"`
	Verdict string `json:"verdict,omitempty"`
	// Reason is why a failed or undone write was not sent, as a code:
	// reasonEdited, reasonClosed, reasonRefused, reasonUndelivered
	// (queueDone, from failReason), reasonStopped, or reasonEnded (the call
	// ended before Sami's answer); "" for a failed write that was never
	// sent at all, or an undone one. On a sent withdrawal,
	// reasonUndelivered is one Dispatch keeps but has not delivered yet.
	Reason string `json:"reason,omitempty"`
	// Replayed is set on a kept note as Listen gives it to a new call: it
	// came while no call was on, or before its page said it had it.
	Replayed bool `json:"replayed,omitempty"`
	// Detail is what the relay settled of a sent message's delivery.
	Detail  string    `json:"detail,omitempty"`
	Session string    `json:"session,omitempty"`
	At      time.Time `json:"at"`
	// acked and heard are set on a kept note once the live page has it
	// (Ack) and once its line was heard to its end (Heard): with both, it
	// is done (doneWith).
	acked, heard bool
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
	// QueueWait is how long a write waits, in at-once mode, after Sami
	// heard its proposal to its end; 0 is QueueWait.
	QueueWait time.Duration
	// ReplyPoll is how often an agent's reply is looked for, ReplyWatch for
	// how long after the message; 0 is 10 s and 30 minutes.
	ReplyPoll, ReplyWatch time.Duration
	// Decline turns decline_ask on. Off, it proposes and sends nothing and
	// tells the voice to have Sami decline in Dispatch: Dispatch's decline
	// route checks no edit revision, so an edit between the read and the
	// decline could decline a question Sami never heard. Turn it on, and
	// the instructions' decline line (workRules) with it, once the route
	// takes expected_edited_at.
	Decline bool
	// Mode is how a proposal leaves; the zero value is PostConfirm.
	Mode PostMode
	// Outcomes is the line the program says of each write's outcome, as
	// audio (MakeOutcomes). Writes run only when it holds every line: nil,
	// or a line missing, turns every write off.
	Outcomes *Outcomes
	// NotesPath is the file that keeps the write outcome notes no page has
	// acknowledged across a restart; "" keeps them in memory only.
	NotesPath string
	Logf      func(string, ...any)
}

// handler is one phone function.
type handler struct {
	function tools.Function
	run      func(context.Context, *tools.Call) tools.Result
}

// askSnap is an ask as the voice last read it to the model: what Sami was
// told. A proposal on the ask is bound to it, and refused when the ask has
// changed since.
type askSnap struct {
	EditedAt         *string
	Labels           []string
	RequestedVersion int
	// Docs is each document an approval asks to approve, at the version
	// asked when it was read.
	Docs []ApprovalDoc
	// Read is set once read_ask read the whole ask, each document of an
	// approval with its version: a review is proposed only on such a read.
	Read bool
	// Title, Question, IssueKey and Session (its author's) are what the ask
	// is named by: a claim names it by them (NamedAsks), and a comment's or
	// a message's proposal names its target by the title. Agent is the
	// title of the session that asked it, if a session did: a message's
	// proposal names the agent by it.
	Title, Question, IssueKey, Session, Agent string
}

// names are what Sami's words, and the voice's, name the ask by: its
// issue's title, its question and its documents.
func (s *askSnap) names() []string {
	out := []string{s.Title, s.Question}
	for i := range s.Docs {
		out = append(out, s.Docs[i].Name)
	}
	return out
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
func changedSince(snap *askSnap, a *Ask) string {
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
func stillOpen(snap *askSnap, a *Ask) string {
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

// runningCall is a function call begun and not ended.
type runningCall struct {
	ctx       context.Context
	cancel    context.CancelFunc
	taken     bool   // Run took it
	cancelled bool   // Cancel came: it proposes nothing from then on
	act       string // the write it proposed
}

// registry is one conversation's function calls: an id is its own, so an
// id a closed conversation used runs in a new one.
type registry struct {
	running map[string]*runningCall
	// done is each call id that ran, was refused or was cancelled, with the
	// write it queued: the same id is not run again.
	done map[string]string
}

func newRegistry() *registry {
	return &registry{running: map[string]*runningCall{}, done: map[string]string{}}
}

// callRef names a call in its conversation, in the context it runs under.
type callRef struct{ conv, id string }

type callRefKey struct{}

// maxPending bounds the write outcome notes kept until the page
// acknowledges them.
const maxPending = 20

// workersWait bounds Close's wait for the call workers.
const workersWait = 30 * time.Second

// Functions is what the phone voice can call: the function set's Dispatch
// reads and the phone's Inbox functions, declared to the engine as one list.
type Functions struct {
	cfg      FunctionsConfig
	mode     PostMode
	handlers map[string]handler
	queue    *Queue
	logf     func(string, ...any)
	// audioWait is audioWindow, the audio window before the input latency
	// the page reports (Call.windowLocked). yesUntimed has a plain yes
	// commit with no timing at all: tests whose yes comes at once, with no
	// microphone audio, set them to 0 and true.
	audioWait  time.Duration
	yesUntimed bool
	// workers counts the call workers running (Go); Close waits for them.
	workers sync.WaitGroup

	mu sync.Mutex
	// convs is each open conversation's registry; "" is that of calls run
	// with no conversation (Functions.Run).
	convs map[string]*registry
	nConv int
	// closing is set by Close: no worker starts, and nothing is proposed,
	// from then on.
	closing bool
	// pending is each write outcome note the live page has not
	// acknowledged yet, as the notes file keeps it (saveNotesLocked).
	pending []Note
	nNotes  int
	refs    map[string]string // ask ref (a1) to ask id
	ids     map[string]string // ask id to ref
	snaps   map[string]askSnap
	// acts is every write, from its proposal to its outcome, oldest first
	// (maxActs at most); proposed is the one proposal waiting to be heard
	// or answered, if any: a new proposal drops it.
	acts     []*act
	nActs    int
	proposed *act
	// undos is each utterance of Sami's that made an undo (his spoken undo,
	// or the voice's undo call), with when and what it did: one utterance
	// makes one undo.
	undos     map[string]undoRecord
	replies   []Note
	seen      map[string]bool // reply ids already noted
	listeners map[int]func(*Note)
	nListen   int
	ctx       context.Context
	stop      context.CancelFunc
}

// NewFunctions returns the phone's functions.
//
//nolint:gocritic // The config is read once, as the program starts; its callers build it in place.
func NewFunctions(cfg FunctionsConfig) *Functions {
	f := &Functions{
		cfg: cfg, mode: cfg.Mode, handlers: map[string]handler{}, convs: map[string]*registry{"": newRegistry()},
		refs: map[string]string{}, ids: map[string]string{}, snaps: map[string]askSnap{}, seen: map[string]bool{}, listeners: map[int]func(*Note){},
		undos: map[string]undoRecord{}, logf: cfg.Logf, audioWait: audioWindow,
	}
	if f.logf == nil {
		f.logf = logf
	}
	f.loadNotes()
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

// Mode is how a proposal leaves.
func (f *Functions) Mode() PostMode { return f.mode }

// Conversation is one conversation's side of the functions: its call ids
// are its own, and End drops them.
type Conversation struct {
	f   *Functions
	key string
}

// Conversation opens a conversation's registry of calls.
func (f *Functions) Conversation() *Conversation {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nConv++
	key := "conv" + strconv.Itoa(f.nConv)
	f.convs[key] = newRegistry()
	return &Conversation{f: f, key: key}
}

// Begin is Functions.Begin in the conversation.
func (c *Conversation) Begin(ctx context.Context, id string) bool { return c.f.begin(ctx, c.key, id) }

// Run is Functions.Run in the conversation.
func (c *Conversation) Run(ctx context.Context, call *tools.Call) tools.Result {
	return c.f.run(ctx, c.key, call)
}

// Cancel is Functions.Cancel in the conversation.
func (c *Conversation) Cancel(id string) (undone Pending, ok bool) { return c.f.cancel(c.key, id) }

// Refuse is Functions.Refuse in the conversation.
func (c *Conversation) Refuse(call *tools.Call, why, say string) tools.Result {
	return c.f.refuse(c.key, call, why, say)
}

// End drops the conversation's registry, so its ids are free again, and
// its proposal still waiting, which never leaves: the call that would say
// it, or hear Sami's answer, ended (callEndedLocked).
func (c *Conversation) End() {
	f := c.f
	f.mu.Lock()
	delete(f.convs, c.key)
	var n *Note
	if w := f.proposed; w != nil && w.Conv == c.key {
		n = f.callEndedLocked(w, "the call ended before it was sent")
	}
	f.mu.Unlock()
	if n != nil {
		f.note(n)
	}
}

// callEndedLocked ends proposal w unsent, for why, as its call ends or the
// voice stops (endedLocked), and is the note the caller sends, or nil. One
// Sami heard to its end, or was hearing (the voice had begun it), gives an
// undone note, as dropLocked's do: no answer of his is coming, and he must
// hear that it was not sent, on the next call if no call is left to say it
// (Functions.note keeps it). Its reason, and that of endedLocked's failure
// note in at-once mode, is the call's end (reasonEnded). f.mu is held.
func (f *Functions) callEndedLocked(w *act, why string) *Note {
	n := f.endedLocked(w, why, false)
	if n == nil && (!w.HeardAt.IsZero() || w.begun) {
		n = &Note{Kind: "undone", Act: w.ID, Ask: w.AskID, Title: w.Title, Text: "the proposed " + w.Summary + " was not sent: " + why}
	}
	if n != nil {
		n.Reason = reasonEnded
	}
	return n
}

// Go runs fn, a call's worker, and reports true; once Close has begun it
// runs nothing and reports false. Close waits for the workers it ran.
func (f *Functions) Go(fn func()) bool {
	f.mu.Lock()
	if f.closing {
		f.mu.Unlock()
		return false
	}
	f.workers.Add(1)
	f.mu.Unlock()
	go func() {
		defer f.workers.Done()
		fn()
	}()
	return true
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
		f.handlers[name] = handler{function: tools.Function{Name: name, Description: description, Parameters: params, Writes: writes}, run: run}
	}
	if f.cfg.Dispatch != nil {
		leaves := f.leaves()
		add("inbox", "List the asks that wait on Sami in his Dispatch Inbox, most urgent first. Each ask has a ref (a1, a2, …) for the other functions; never say a ref, an id or a link aloud. An ask marked changed_since_read changed since it was read to Sami: call read_ask and tell him what it says now before he decides on it.", json.RawMessage(noArgs), false, f.inbox)
		add("read_ask", "Read one ask in full: its question, its options with what each does, who asks and their session, its thread, the pull requests it names, and for an approval every document it asks to approve, each with its version and what changed in it since the version Sami approved, or else since the version before, or that what changed cannot be told. Tell Sami all of it, each document of an approval with its version: a review is proposed only after this read.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox, such as a2"}`, `"ask"`), false, f.readAsk)
		add("answer_ask", "Propose an answer to a question ask with Sami's choice. option is the exact label of the option he chose, or its number; text is his own words for the answer, when he gave any; one of the two is needed."+leaves, schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"option":{"type":"string","description":"The chosen option's exact label or number; separate several with |"},"text":{"type":"string","description":"Sami's own words for the answer, if he gave any"}`, `"ask"`), true, f.answerAsk)
		add("review", "Propose a verdict on an approval ask: decision approve, or request_changes with reason, what Sami wants changed, in his words. The verdict is on every document the ask holds: call read_ask first and tell him each one with its version."+leaves, schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"decision":{"type":"string","description":"approve or request_changes"},"reason":{"type":"string","description":"Sami's words; required to request changes"}`, `"ask","decision"`), true, f.review)
		if f.cfg.Decline {
			add("decline_ask", "Propose to decline an ask: it closes with no answer, and the asking agent decides without one."+leaves, schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"note":{"type":"string","description":"Sami's words, if any"}`, `"ask"`), true, f.declineAsk)
		} else {
			// It sends nothing, so it is no write: the voice always learns
			// to send Sami to Dispatch.
			add("decline_ask", "Declines are made in Dispatch, not by voice: this declines nothing, and tells you what to say when Sami asks to decline an ask.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"note":{"type":"string","description":"Sami's words, if any"}`, `"ask"`), false, f.declineAsk)
		}
		add("comment", "Propose a comment on an issue as Sami. body is what he asked to say: draft it only from his words."+leaves, schema(`"issue":{"type":"string","description":"The issue key, from read_ask's issue_key"},"body":{"type":"string"}`, `"issue","body"`), true, f.comment)
		add("ask_agent", "Propose a question to an agent session as Sami: a side question, whose reply comes later as a note. target is the session id, from read_ask's asked_by_session. text is what he asked to ask: draft it only from his words."+leaves, schema(`"target":{"type":"string","description":"The session id"},"text":{"type":"string"}`, `"target","text"`), true, f.askAgent)
		add("tell_agent", "Propose a message to an agent session that directs its work, as Sami. target is the session id, from read_ask's asked_by_session. text is what he asked to tell it: draft it only from his words."+leaves, schema(`"target":{"type":"string","description":"The session id"},"text":{"type":"string"}`, `"target","text"`), true, f.tellAgent)
		add("agent_replies", "Read the replies agents sent to the messages Sami sent from this voice.", json.RawMessage(noArgs), false, f.agentReplies)
		add("undo", "Take back one write, once per request of Sami's. When Sami says only \"undo\", \"cancel that\" or \"don't send it\", the program has already taken back his newest write itself and tells you so: call this only for other wording. Leave act empty for his newest write, in any state; give act (w1, w2, … from a write's result) only when he names an older write. A proposal not sent yet is dropped at once, and of the writes in their undo time only the newest can be cancelled by voice: an older one is cancelled with its undo button on the screen. A sent comment or message is taken back through a new proposal to delete or withdraw it, which you say word for word like any other. A sent answer or review cannot be taken back. Tell Sami the line its result gives.", schema(`"act":{"type":"string","description":"The act of the write Sami names, from its result (w1, w2, …); empty for his newest write"}`, ``), true, f.undo)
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
	for id := range f.snaps {
		out[id] = slices.Clone(f.snaps[id].Labels)
	}
	return out
}

// ActState is the state of write act: StateProposed or StateDropped
// before it reaches the queue, then the queue's (StateQueued and the
// rest); "" for no such act.
func (f *Functions) ActState(act string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w := f.findLocked(act); w != nil {
		return f.stateLocked(w)
	}
	return ""
}

// Begin registers call id as the engine gives it, before anything runs it:
// a cancel that comes before Run starts still stops it. It refuses an id
// that was begun, run, refused or cancelled before, so one call is never
// made twice. It is for calls in no conversation; a call's own are its
// Conversation's.
func (f *Functions) Begin(ctx context.Context, id string) bool { return f.begin(ctx, "", id) }

func (f *Functions) begin(ctx context.Context, conv, id string) bool {
	if id == "" {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reg := f.convs[conv]
	if reg == nil {
		return false // the conversation ended
	}
	if _, done := reg.done[id]; done || reg.running[id] != nil {
		return false
	}
	c, cancel := context.WithCancel(ctx)
	reg.running[id] = &runningCall{ctx: c, cancel: cancel}
	return true
}

// take is the context a run of call id runs under, registering the call
// when no Begin did, or why it must not run.
func (f *Functions) take(ctx context.Context, conv, id string) (context.Context, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == "" {
		return ctx, "" // a call with no id cannot be cancelled or repeated
	}
	reg := f.convs[conv]
	if reg == nil {
		return nil, "The conversation of this call has ended."
	}
	r := reg.running[id]
	_, done := reg.done[id]
	switch {
	case r != nil && !r.taken:
		r.taken = true
	case r != nil || done:
		return nil, "A function call with this id was already run or cancelled."
	default:
		c, cancel := context.WithCancel(ctx)
		r = &runningCall{ctx: c, cancel: cancel, taken: true}
		reg.running[id] = r
	}
	return context.WithValue(r.ctx, callRefKey{}, callRef{conv: conv, id: id}), ""
}

// finish ends call id: it is done, and never runs again. The write it
// queued stays on its record, for a cancel that comes after its run.
func (f *Functions) finish(conv, id string) {
	f.mu.Lock()
	var r *runningCall
	if reg := f.convs[conv]; reg != nil {
		r = reg.running[id]
		delete(reg.running, id)
		if id != "" {
			act := ""
			if r != nil {
				act = r.act
			}
			reg.done[id] = act
		}
	}
	f.mu.Unlock()
	if r != nil {
		r.cancel()
	}
}

// Refuse ends a begun call without running it, and records why. say tells
// the model what to say to Sami.
func (f *Functions) Refuse(call *tools.Call, why, say string) tools.Result {
	return f.refuse("", call, why, say)
}

func (f *Functions) refuse(conv string, call *tools.Call, why, say string) tools.Result {
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	f.cfg.Audit.Write(call.ID, "write_refused", map[string]any{"function": call.Name, "why": why})
	f.finish(conv, call.ID)
	out := map[string]string{"error": why}
	if say != "" {
		out["say"] = say
	}
	r := jsonOut(tools.StatusRefused, out)
	f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": r.Output})
	return r
}

// Run runs a call in no conversation, and records it and its result in
// the audit log.
func (f *Functions) Run(ctx context.Context, call *tools.Call) tools.Result {
	return f.run(ctx, "", call)
}

func (f *Functions) run(ctx context.Context, conv string, call *tools.Call) tools.Result {
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	ctx, why := f.take(ctx, conv, call.ID)
	if why != "" {
		r := refused(why)
		f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": r.Output})
		return r
	}
	defer f.finish(conv, call.ID)
	var r tools.Result
	h, ok := f.handlers[call.Name]
	switch {
	case ok && h.function.Writes && f.cfg.Outcomes.Off() != "":
		// A write runs only with every outcome line made (FunctionsConfig.Outcomes).
		r = writesOff()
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

// Cancel withdraws a call in no conversation (Conversation.Cancel).
func (f *Functions) Cancel(id string) (undone Pending, ok bool) { return f.cancel("", id) }

// cancel withdraws a call: a write not yet proposed is never proposed, the
// proposal it made is dropped, and a write of it the queue still holds is
// cancelled: the engine takes no answer of a call it withdrew, so the voice
// never tells Sami of it. A call cancelled before it was begun never runs.
// It reports the write it took back.
func (f *Functions) cancel(conv, id string) (undone Pending, ok bool) {
	f.mu.Lock()
	var r *runningCall
	act := ""
	if reg := f.convs[conv]; reg != nil {
		r = reg.running[id]
		switch {
		case r != nil:
			r.cancelled = true
			act = r.act
		case id != "":
			act = reg.done[id]
			reg.done[id] = act
		}
	}
	var dropped *Pending
	var n *Note
	if w := f.findLocked(act); w != nil && w.State == StateProposed {
		n = f.dropLocked(w, "its function call was withdrawn", true)
		p := w.view(StateCancelled)
		dropped = &p
	}
	f.mu.Unlock()
	f.note(n)
	if r != nil {
		r.cancel()
	}
	if f.cfg.Set != nil {
		f.cfg.Set.Cancel(id)
	}
	if dropped != nil {
		return *dropped, true
	}
	if act == "" {
		return Pending{}, false
	}
	p, err := f.queue.Undo(act)
	if err != nil {
		return Pending{}, false
	}
	f.cfg.Audit.Write(id, "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "by": "cancel"})
	f.note(undoneNote(&p, "its function call was withdrawn"))
	return p, true
}

// undoneNote is the note of write p, cancelled in its undo time, for why:
// the page and the call's outcome line tell Sami it was not sent.
func undoneNote(p *Pending, why string) *Note {
	return &Note{Kind: "undone", Act: p.Act, Ask: p.AskID, Title: p.Title, Text: p.Summary + ": not sent: " + why}
}

// askName is how a proposal names ask id, on issue key, whose question is
// q, besides the issue's title, or why it cannot. With no other ask read to
// Sami on the issue, or on an issue whose title sounds the same (Sol's
// seventh review: two issues both titled "Release checklist" made first
// proposals that sounded the same), it says nothing more: the title tells
// the ask apart, and every word of a proposal costs Sami time before his
// yes counts. Else it is the question's first maxQuestionWords words
// (spokenQuestion), if no other such ask's question sounds the same by
// them; else at most maxQuestionWords words of it from the first word
// where it differs from every other such question, marked "…" where cut,
// if no other question holds those words; else why says it cannot be told
// apart by ear (Sol's sixth review: two questions alike in their first
// twelve words made first proposals that sounded the same).
func (f *Functions) askName(id, key, q string) (name, why string) {
	f.mu.Lock()
	title := wordsOf(spokenTitle(f.snaps[id].Title))
	var others [][]string
	for other := range f.snaps {
		if s := f.snaps[other]; other != id && (key != "" && strings.EqualFold(s.IssueKey, key) || slices.Equal(wordsOf(spokenTitle(s.Title)), title)) {
			others = append(others, questionWords(s.Question))
		}
	}
	f.mu.Unlock()
	if len(others) == 0 {
		return "", ""
	}
	words := questionWords(q)
	if len(words) == 0 {
		return "", "it has no question to tell it apart from another ask on the same issue or with the same title"
	}
	head, cut := words, len(words) > maxQuestionWords
	if cut {
		head = words[:maxQuestionWords]
	}
	clash, lead := false, 0
	for _, o := range others {
		clash = clash || cut && keysAt(o, 0, head) || !cut && len(o) == len(words) && keysAt(o, 0, words)
		lead = max(lead, sharedLead(words, o))
	}
	if !clash {
		return spokenQuestion(q), ""
	}
	if lead < len(words) {
		end := min(len(words), lead+maxQuestionWords)
		tail, held := words[lead:end], false
		for _, o := range others {
			for k := 0; k+len(tail) <= len(o) && !held; k++ {
				held = keysAt(o, k, tail)
			}
		}
		if !held {
			name = "… " + strings.Join(tail, " ")
			if end < len(words) {
				name += " …"
			}
			return strings.ReplaceAll(name, `"`, "'"), ""
		}
	}
	return "", "its question cannot be told apart from another ask's, on the same issue or with the same title, within twelve words"
}

// sameAsk refuses call, on ask id, for why: a proposal of it would sound
// the same as one on another ask (askName), so Sami could not tell by ear
// which ask he says yes to.
func (f *Functions) sameAsk(call *tools.Call, id, why string) tools.Result {
	f.cfg.Audit.Write(call.ID, "refused_same_words", map[string]any{"function": call.Name, "ask": id, "why": why})
	return jsonOut(tools.StatusRefused, map[string]string{
		"error": "Nothing was proposed: " + why + ", so Sami could not tell by ear which ask the proposal is on.",
		"say":   "Tell Sami this one has to be done in Dispatch: by voice it would sound the same as another ask on the same issue or with the same title.",
	})
}

// sameTarget refuses call, a comment or a message, for why: its proposal
// would sound the same as one to another target (alikeTarget), so Sami
// could not tell by ear where it goes.
func (f *Functions) sameTarget(call *tools.Call, title, why string) tools.Result {
	f.cfg.Audit.Write(call.ID, "refused_same_words", map[string]any{"function": call.Name, "title": title, "why": why})
	return jsonOut(tools.StatusRefused, map[string]string{
		"error": "Nothing was proposed: " + why + ", so Sami could not tell by ear where it goes.",
		"say":   "Tell Sami this one has to be done in Dispatch: by voice it would sound the same as a write to another target.",
	})
}

// askSpans are the texts a proposal on an ask, of the issue titled title,
// named by name (askName), must say exactly besides its quoted ones: the
// title and the name, since the word match drops marks
// ("rollout-checklist" for "rollout checklist").
func askSpans(title, name string) []string {
	spans := []string{spokenTitle(title)}
	if n := strings.Trim(name, " …"); n != "" {
		spans = append(spans, n)
	}
	return spans
}

// Listen calls fn with each note until remove, first with each write
// outcome note the live page has not acknowledged (Ack), marked Replayed:
// one no call was there to hear, one from before a restart, or one whose
// page went before it said it had it.
func (f *Functions) Listen(fn func(*Note)) (remove func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nListen++
	id := f.nListen
	f.listeners[id] = fn
	// A note replayed to the new call is done once that call's page has it
	// and its line was heard there.
	for i := range f.pending {
		f.pending[i].acked, f.pending[i].heard = false, false
	}
	if pending := slices.Clone(f.pending); len(pending) > 0 {
		go func() {
			for i := range pending {
				pending[i].Replayed = true
				fn(&pending[i])
			}
		}()
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.listeners, id)
	}
}

// Ack takes the live page's word that it has note id: once its line was
// heard too (Heard), it is not sent again.
func (f *Functions) Ack(id string) { f.doneWith(id, func(n *Note) { n.acked = true }) }

// note sends n to each listener, and keeps a write's outcome note (one
// with an outcome line: sent, failed, unknown, undone) for the next page;
// nil is no note.
func (f *Functions) note(n *Note) {
	if n == nil {
		return
	}
	if n.At.IsZero() {
		n.At = time.Now()
	}
	f.mu.Lock()
	if _, ok := outcomeLine(n); ok {
		// Kept until the live page says it has it and its line was heard
		// to its end: Sami hears of it on the next call when no page takes
		// it now, or the call ends before its line did, also after a
		// restart.
		f.nNotes++
		n.ID = "n" + strconv.Itoa(f.nNotes)
		f.pending = append(f.pending, *n)
		if len(f.pending) > maxPending {
			f.pending = f.pending[len(f.pending)-maxPending:]
		}
		f.saveNotesLocked()
	}
	listeners := make([]func(*Note), 0, len(f.listeners))
	for _, fn := range f.listeners {
		listeners = append(listeners, fn)
	}
	if n.Kind == "agent_reply" {
		f.replies = append(f.replies, *n)
	}
	f.mu.Unlock()
	for _, fn := range listeners {
		fn(n)
	}
}

// Close stops the functions as the program stops: admission of new call
// workers and proposals closes, the workers running end (main cancelled
// their calls) or workersWait passes, and the proposal still waiting is
// dropped (only Sami's yes, or in at-once mode his having heard it, sends
// one). Then the queue drains (Queue.Flush): a write still in its undo time
// is cancelled, never sent, since the stop must not take from Sami the
// time he was told he had to stop it, and its failure note says so; a
// write already due, or being sent, goes out and its outcome is audited.
// Then the reply watch stops.
func (f *Functions) Close() {
	f.mu.Lock()
	f.closing = true
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		f.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(workersWait):
		f.logf("phone: call workers still run after %v; the queue is drained without them", workersWait)
	}
	f.mu.Lock()
	var n *Note
	if w := f.proposed; w != nil {
		n = f.callEndedLocked(w, "the voice stopped before it was sent")
	}
	f.mu.Unlock()
	if n != nil {
		f.note(n)
	}
	cancelled := f.queue.Flush()
	for i := range cancelled {
		p := &cancelled[i]
		f.cfg.Audit.Write(p.Call, "cancelled_shutdown", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "summary": p.Summary})
		f.note(&Note{Kind: "failed", Act: p.Act, Ask: p.AskID, Title: p.Title, Reason: reasonStopped,
			Text: p.Summary + ": not sent: the voice stopped before the undo time ended"})
	}
	f.stop()
}

// queueDone takes a queued write's outcome: it is audited, and a note of
// it, with the write's kind and verdict and a failure's reason code
// (failReason), goes to the call, whose program says its outcome line.
func (f *Functions) queueDone(p *Pending) {
	fields := map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "summary": p.Summary}
	n := Note{Kind: "sent", Act: p.Act, Ask: p.AskID, Title: p.Title, Text: p.Summary, Write: p.Kind, Verdict: p.Verdict}
	switch {
	case p.State == StateUnknown:
		fields["error"] = p.Err.Error()
		n.Kind, n.Text = "unknown", p.Summary+": Dispatch gave no clear answer (none came, a server error, or an answer that does not show it made), so it may or may not have reached Dispatch; check it in Dispatch"
		f.cfg.Audit.Write(p.Call, "unknown", fields)
	case p.Err != nil:
		fields["error"] = p.Err.Error()
		n.Kind, n.Text, n.Reason = "failed", p.Summary+": "+speakableError(p.Err), failReason(p.Err)
		fields["reason"] = n.Reason
		f.cfg.Audit.Write(p.Call, "failed", fields)
	default:
		f.mu.Lock()
		if w := f.findLocked(p.Act); w != nil {
			n.Detail = w.Delivery
			if w.undelivered {
				// Dispatch keeps it, and has not delivered it yet: it is not
				// done (outcomeLine says so).
				n.Reason = reasonUndelivered
				fields["reason"] = n.Reason
			}
		}
		f.mu.Unlock()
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
		switch refusalReason(h) {
		case reasonClosed:
			return "the ask closed since it was read, so Dispatch refused it"
		case reasonEdited:
			return "the ask or a document it asks about changed since it was read, so Dispatch refused it"
		}
		if h.Status == 401 || h.Status == 403 {
			return "Dispatch refused the token (" + strconv.Itoa(h.Status) + " " + h.Code + ")"
		}
		return "Dispatch refused it (" + strconv.Itoa(h.Status) + " " + h.Code + ")"
	}
	return "Dispatch gave no clear answer, so it may or may not have reached Dispatch: " + err.Error()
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
// is told. full (read_ask) always takes the ask as it reads now, and marks
// it read whole (askSnap.Read). An Inbox read never replaces a snapshot
// the ask changed from: a proposal stays bound to what Sami heard, and is
// refused until read_ask reads the ask again.
func (f *Functions) brief(a *Ask, questionMax int, full bool) askBrief {
	f.mu.Lock()
	ref := f.refOfLocked(a.ID)
	snap := askSnap{EditedAt: a.EditedAt, Title: Plain(a.Title()), Question: Plain(a.Question), IssueKey: strings.ToUpper(a.IssueKey), Session: a.AuthorSession()}
	if a.Author != nil && a.Author.Origin != nil && snap.Session != "" {
		snap.Agent = Plain(a.Author.Origin.SessionTitle)
	}
	for _, o := range a.Options {
		snap.Labels = append(snap.Labels, o.Label)
	}
	old, had := f.snaps[a.ID]
	if had && snap.Session == "" {
		snap.Session = old.Session // an Inbox row may not name its author
	}
	if had && snap.IssueKey == "" {
		snap.IssueKey = old.IssueKey
	}
	if a.Approval != nil {
		snap.RequestedVersion = a.Approval.RequestedVersion
		snap.Docs = slices.Clone(a.Approval.Docs())
	} else if had && sameEdit(old.EditedAt, a.EditedAt) {
		// An Inbox row with no approval: keep what read_ask read.
		snap.RequestedVersion, snap.Docs = old.RequestedVersion, old.Docs
	}
	changed := false
	switch {
	case full:
		snap.Read = true
		f.snaps[a.ID] = snap
	case !had:
		f.snaps[a.ID] = snap
	case changedSince(&old, a) != "":
		changed = true
	default:
		// The same documents at the same versions: a whole read stays.
		if len(old.Docs) > 0 {
			snap.Docs = old.Docs
		}
		snap.Read = old.Read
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
	// Documents is every document the verdict is on, the first above too,
	// each with what changed in it.
	Documents []docOut `json:"documents"`
	// Say is what the voice must tell Sami of them.
	Say string `json:"say"`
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
	// Each version is made fit for the ear first, so the diff's + and -
	// marks stay.
	out.ComparedWith = since
	out.Changes = cut(lineDiff(Plain(before), Plain(after)), 3000)
	if strings.TrimSpace(out.Changes) == "" {
		out.Changes = "no line changed"
	}
	return out
}

type askFull struct {
	askBrief
	Options        []optionOut  `json:"options,omitempty"`
	IssueKey       string       `json:"issue_key"`
	AskedBySession string       `json:"asked_by_session,omitempty"`
	Thread         []replyOut   `json:"thread,omitempty"`
	Approval       *approvalOut `json:"approval,omitempty"`
}

// approvalNext is what an approval's read tells the voice to do next. In
// recorded live calls on 2026-12-31 the voice read the documents and then
// stopped, with no review call before Sami spoke again, on 27 of 129 turns
// in which he asked to approve or answer: the rule in its instructions
// (call review in the same turn) was not enough at that point of the turn.
const approvalNext = "Then, if Sami asked to approve it or to request changes, call review in this same reply, right after you tell him: do not stop to wait for him, since its proposal is his confirmation."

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
		out := &approvalOut{Document: Plain(ap.Name), RequestedVersion: ap.RequestedVersion,
			Say: "Tell Sami every document, its version and what changed in it. For a document with changes_unavailable, say that what changed in it cannot be told, and why; for one with first_version, that it is new. " + approvalNext}
		if ap.Approved != nil {
			out.ApprovedVersion = ap.Approved.Version
		}
		for _, doc := range ap.Docs() {
			approved := 0
			if doc.ArtifactID == ap.ArtifactID {
				approved = out.ApprovedVersion
			}
			out.Documents = append(out.Documents, f.docChanges(ctx, &doc, approved))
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
	// The proposal is bound to the ask as it was read to Sami: its id, its
	// options and its last edit. Nothing reads it again before it is sent:
	// Dispatch refuses the answer if the ask was edited or closed since.
	snap, ok := f.snapshot(id)
	if !ok {
		return refused("Read the ask to Sami first (inbox or read_ask): a proposal is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if a.Kind == "approval" {
		return refused("This ask is an approval: use review.")
	}
	if why := stillOpen(&snap, &a); why != "" {
		return refused(why)
	}
	options := make([]Option, len(snap.Labels))
	for i, l := range snap.Labels {
		options[i].Label = l
	}
	labels, err := matchOptions(options, args.Option)
	if err != nil {
		return refused(err.Error())
	}
	text, err := freeText(args.Text)
	if err != nil {
		return refused(err.Error())
	}
	if len(labels) == 0 && text == "" {
		return refused("Say which option Sami chose, or his words for the answer.")
	}
	var chosen []string
	for _, l := range labels {
		chosen = append(chosen, "option "+spokenNumber(slices.Index(snap.Labels, l)+1)+", "+quoted(l))
	}
	// The proposal names the ask's question besides its issue only when
	// another ask is on that issue, and only by words that tell it apart
	// (askName): two asks on one issue with the same options must not
	// sound the same.
	q, why := f.askName(a.ID, snap.IssueKey, snap.Question)
	if why != "" {
		return f.sameAsk(call, a.ID, why)
	}
	sentence := "Answer " + spokenTitle(snap.Title)
	if q != "" {
		sentence += ", the question " + quoted(q) + ","
	}
	summary := "answer " + strings.Join(labels, " and ")
	switch {
	case len(labels) == 0:
		sentence += " with the text: " + quoted(text)
		summary = "answer with text"
	case text != "":
		sentence += " with " + spokenList(chosen) + ", and the text: " + quoted(text)
		summary += ", with text"
	default:
		sentence += " with " + spokenList(chosen)
	}
	spans := append(askSpans(snap.Title, q), labels...)
	if text != "" {
		spans = append(spans, text)
	}
	body, editedAt, askID, d := f.signed(text), snap.EditedAt, a.ID, f.cfg.Dispatch
	return f.propose(ctx, call, &act{Kind: "answer_ask", AskID: askID, asks: []string{askID}, Title: snap.Title, Summary: summary,
		Sentence: endSentence(sentence), Text: text, verbs: phrases("answer", "send"), spans: spans,
		send: func(ctx context.Context) error { return d.Answer(ctx, askID, labels, body, editedAt) }})
}

// versionsMoved says how the documents an approval holds now differ from
// those at the versions Sami heard, or "": a review is bound to the
// versions he heard.
func versionsMoved(heard, now []ApprovalDoc) string {
	for i := range now {
		n := &now[i]
		j := slices.IndexFunc(heard, func(h ApprovalDoc) bool { return h.ArtifactID == n.ArtifactID })
		switch {
		case j < 0:
			return Plain(n.Name) + " was added to the approval since Sami heard it. Call read_ask and tell him what it asks now before he decides."
		case heard[j].RequestedVersion != n.RequestedVersion:
			return fmt.Sprintf("%s is at version %d now, and Sami heard version %d. Call read_ask and tell him what changed before he decides.",
				Plain(n.Name), n.RequestedVersion, heard[j].RequestedVersion)
		}
	}
	if len(heard) != len(now) {
		return "A document was taken out of the approval since Sami heard it. Call read_ask and tell him what it asks now before he decides."
	}
	return ""
}

// verdictLabel is the label of the approval ask's option for verdict
// (approve, changes), as the ask lists it, else Dispatch's own.
func verdictLabel(labels []string, changes bool) string {
	for _, l := range labels {
		n := norm(l)
		if !changes && n == "approve" || changes && strings.Contains(n, "change") {
			return l
		}
	}
	if changes {
		return "Request changes"
	}
	return "Approve"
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
	changes := false
	switch d := norm(args.Decision); {
	case strings.HasPrefix(d, "approve"):
	case strings.Contains(d, "change") || strings.HasPrefix(d, "reject"):
		changes = true
	default:
		return refused("decision is approve or request_changes")
	}
	reason, err := freeText(args.Reason)
	if err != nil {
		return refused(err.Error())
	}
	if changes && reason == "" {
		return refused("Ask Sami what he wants changed: request_changes needs his reason.")
	}
	// The proposal names every document at the version read_ask read to
	// Sami, and is bound to that read: nothing reads the ask again before
	// it is sent.
	snap, ok := f.snapshot(id)
	if !ok || !snap.Read || snap.RequestedVersion <= 0 || len(snap.Docs) == 0 {
		return refused("Call read_ask first and tell Sami each document, its version and what changed in it: a review is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if a.Kind != "approval" || a.Approval == nil || a.Approval.ArtifactID == "" || a.Approval.RequestedVersion <= 0 {
		return refused("This ask is not an approval: use answer_ask.")
	}
	// Refused here, before anything is proposed, when a document is at
	// another version than Sami heard; Dispatch's expected_edited_at check
	// is the guard at the send.
	if why := versionsMoved(snap.Docs, a.Approval.Docs()); why != "" {
		return refused(why)
	}
	if why := stillOpen(&snap, &a); why != "" {
		return refused(why)
	}
	// A document whose name holds a mark the word match drops ("C++
	// guide.md": "C guide" matches every word) could be named in other
	// words, or the mark left out, with the playback still heard.
	for i := range snap.Docs {
		if m := docMark(snap.Docs[i].Name); m != "" {
			f.cfg.Audit.Write(call.ID, "refused_doc_mark", map[string]any{"function": call.Name, "ask": a.ID, "document": snap.Docs[i].Name, "mark": m})
			return jsonOut(tools.StatusRefused, map[string]string{
				"error": "Nothing was proposed: the name of the document " + Plain(snap.Docs[i].Name) + " holds the mark " + quoted(m) + ", which the check of what Sami heard cannot hear, so he could not be sure which document he decides on.",
				"say":   "Tell Sami this approval has to be decided in Dispatch: one of its documents' names cannot be said safely by voice."})
		}
	}
	// Two documents said the same ("release-notes.md", "release_notes.txt",
	// "Release notes.md") would leave Sami unable to tell which version he
	// decides on: their words are compared as the word match takes them.
	spoken := make([]string, len(snap.Docs))
	for i := range snap.Docs {
		spoken[i] = strings.Join(wordsOf(spokenDoc(snap.Docs[i].Name)), " ")
		if j := slices.Index(spoken[:i], spoken[i]); j >= 0 {
			f.cfg.Audit.Write(call.ID, "refused_same_words", map[string]any{"function": call.Name, "ask": a.ID, "documents": []string{snap.Docs[j].Name, snap.Docs[i].Name}})
			return jsonOut(tools.StatusRefused, map[string]string{
				"error": "Nothing was proposed: two documents of this approval, " + Plain(snap.Docs[j].Name) + " and " + Plain(snap.Docs[i].Name) + ", sound the same by voice, so Sami could not tell which version he decides on.",
				"say":   "Tell Sami this approval has to be decided in Dispatch: two of its documents sound the same by voice."})
		}
	}
	docs := make([]string, len(snap.Docs))
	for i := range snap.Docs {
		docs[i] = spokenDoc(snap.Docs[i].Name) + " version " + spokenNumber(snap.Docs[i].RequestedVersion)
	}
	q, why := f.askName(a.ID, snap.IssueKey, snap.Question)
	if why != "" {
		return f.sameAsk(call, a.ID, why)
	}
	ask := ""
	if q != "" {
		ask = ", the ask " + quoted(q)
	}
	sentence := "Approve " + spokenTitle(snap.Title) + ask + ": " + spokenList(docs)
	summary, verbs := "approval of "+spokenList(docs), phrases("approve", "send")
	if changes {
		sentence = "Request changes to " + spokenTitle(snap.Title) + ask + ": " + spokenList(docs)
		summary, verbs = "request for changes to "+spokenList(docs), phrases("request changes", "send")
	}
	// Each document's name and version must be said as written, as the
	// title and the ask's name (askSpans).
	spans := append(askSpans(snap.Title, q), docs...)
	if reason != "" {
		sentence += ", and the reason: " + quoted(reason)
		spans = append(spans, reason)
	}
	// The verdict is the approval ask's own answer: it names this ask, and
	// Dispatch takes it only while the ask is open and as Sami heard it. A
	// new version of any of its documents moves the ask and its edited_at,
	// so expected_edited_at refuses a verdict on a version he never heard
	// (409 ASK_EDITED), and a closed ask refuses it (409 ASK_CLOSED).
	label, body, editedAt, askID, d := verdictLabel(snap.Labels, changes), f.signed(reason), snap.EditedAt, a.ID, f.cfg.Dispatch
	verdict := verdictApprove
	if changes {
		verdict = verdictChanges
	}
	return f.propose(ctx, call, &act{Kind: "review", Verdict: verdict, AskID: askID, asks: []string{askID}, Title: snap.Title, Summary: summary,
		Sentence: endSentence(sentence), Text: reason, verbs: verbs, spans: spans,
		send: func(ctx context.Context) error { return d.Answer(ctx, askID, []string{label}, body, editedAt) }})
}

func (f *Functions) declineAsk(ctx context.Context, call *tools.Call) tools.Result {
	if !f.cfg.Decline {
		f.cfg.Audit.Write(call.ID, "decline_off", map[string]any{"args": string(call.Args)})
		return jsonOut(tools.StatusRefused, map[string]string{"error": "Declines are not made by voice: nothing was declined.",
			"say": "Tell Sami to decline it in Dispatch: the voice does not decline asks."})
	}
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
		return refused("Read the ask to Sami first (inbox or read_ask): a proposal is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if why := stillOpen(&snap, &a); why != "" {
		return refused(why)
	}
	text, err := freeText(args.Note)
	if err != nil {
		return refused(err.Error())
	}
	q, why := f.askName(a.ID, snap.IssueKey, snap.Question)
	if why != "" {
		return f.sameAsk(call, a.ID, why)
	}
	sentence := "Decline " + spokenTitle(snap.Title)
	if q != "" {
		sentence += ", the ask " + quoted(q)
	}
	spans := askSpans(snap.Title, q)
	if text != "" {
		sentence += ", with the note: " + quoted(text)
		spans = append(spans, text)
	}
	note, askID, d := f.signed(text), a.ID, f.cfg.Dispatch
	return f.propose(ctx, call, &act{Kind: "decline_ask", AskID: askID, asks: []string{askID}, Title: snap.Title, Summary: "decline",
		Sentence: endSentence(sentence), Text: text, verbs: phrases("decline", "send"), spans: spans,
		send: func(ctx context.Context) error {
			// The decline route takes no edit guard: read the ask again just
			// before it leaves, and send nothing if it closed or changed.
			now, err := d.ReadAsk(ctx, askID)
			if err != nil {
				return fmt.Errorf("%w: read the ask before declining: %w", errNotSent, err)
			}
			if why := stillOpen(&snap, &now); why != "" {
				return fmt.Errorf("%w: %s, so the decline did not leave", errNotSent, why)
			}
			return d.Decline(ctx, askID, note)
		}})
}

func (f *Functions) comment(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Issue string `json:"issue"`
		Body  string `json:"body"`
	}
	if err := decode(call, &args); err != nil {
		return refused("issue and body are required")
	}
	issue := strings.ToUpper(strings.TrimSpace(args.Issue))
	body, err := freeText(args.Body)
	switch {
	case err != nil:
		return refused(err.Error())
	case issue == "" || body == "":
		return refused("issue and body are required")
	}
	title, _, asks := f.onTarget(issue, "")
	if len(asks) == 0 {
		return refused("No ask read to Sami is on that issue: read it first (inbox or read_ask), so the proposal names the issue the comment goes on.")
	}
	if f.alikeTarget(issue, "", title, "") {
		return f.sameTarget(call, title, "another issue read to Sami has a title that sounds the same as this one's")
	}
	signed, d := f.signed(body), f.cfg.Dispatch
	w := &act{Kind: "comment", asks: asks, Title: title, Summary: "comment", Issue: issue, Text: body, verbs: phrases("post", "comment", "send"),
		spans: []string{spokenTitle(title), body}, Sentence: endSentence("Post this comment on " + spokenTitle(title) + ": " + quoted(body))}
	w.send = func(ctx context.Context) error {
		id, err := d.Comment(ctx, issue, signed)
		if err != nil {
			return err
		}
		f.mu.Lock()
		w.Made = id
		f.mu.Unlock()
		return nil
	}
	return f.propose(ctx, call, w)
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
	if err := decode(call, &args); err != nil {
		return refused("target and text are required")
	}
	session := strings.TrimSpace(args.Target)
	text, err := freeText(args.Text)
	switch {
	case err != nil:
		return refused(err.Error())
	case session == "" || text == "":
		return refused("target and text are required")
	case !safeID(session) || len(session) < 20:
		return refused("target is a session id, from read_ask's asked_by_session")
	}
	title, agent, asks := f.onTarget("", session)
	if len(asks) == 0 {
		return refused("No ask read to Sami was written by that session: read its ask first (read_ask gives asked_by_session), so the proposal names the agent.")
	}
	if f.alikeTarget("", session, title, agent) {
		return f.sameTarget(call, title, "an ask another agent wrote has a title and an agent that sound the same as this one's")
	}
	verb, summary := "tell", "message to the agent"
	if delivery == "btw" {
		verb, summary = "ask", "question to the agent"
	}
	who, spans := "the agent that asked about "+spokenTitle(title), []string{spokenTitle(title), text}
	if agent != "" {
		who = "the agent working on " + spokenTitle(agent) + ", which asked about " + spokenTitle(title)
		spans = append(spans, spokenTitle(agent))
	}
	body, d := f.signed(text), f.cfg.Dispatch
	w := &act{Kind: call.Name, asks: asks, Title: title, Summary: summary, Session: session, Text: text, agent: agent, verbs: phrases(verb, "send"),
		spans: spans, Sentence: endSentence(strings.ToUpper(verb[:1]) + verb[1:] + " " + who + ": " + quoted(text))}
	w.send = func(ctx context.Context) error {
		sent, err := d.SendToAgent(ctx, session, body, delivery, "")
		if err != nil {
			return err
		}
		// What the relay settled within a second is all that is known of
		// the delivery: the outcome says no more than it.
		settled := "Dispatch took it; its delivery is not settled yet"
		switch sent.State {
		case "failed":
			f.mu.Lock()
			w.Made = sent.ID
			f.mu.Unlock()
			return undelivered(cut(Plain(sent.Error), 200))
		case "queued":
			settled = "the session is not running now: it gets the message when it runs again"
		case "sent", "accepted":
			settled = "delivered to the session"
		}
		f.mu.Lock()
		w.Made, w.Delivery = sent.ID, settled
		f.mu.Unlock()
		go f.watchReplies(sent.ID, session)
		return nil
	}
	return f.propose(ctx, call, w)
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
